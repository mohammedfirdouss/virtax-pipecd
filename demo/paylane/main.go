// PayLane is the demo app the virtax plugin releases. It keeps a payment
// ledger under /var/lib/paylane, on the machine's data disk, so every new
// release (and every rehearsal) starts on a copy of the live ledger.
//
// The behaviour of each release is fixed at build time (see the Dockerfile):
//
//	v1    schema 1; its first start writes the ledger, including rows imported
//	      from the old system in their own format
//	v2    schema 2 (amounts in cents); the migration cannot read imported rows
//	v2.1  the migration reads them, but the server leaks memory
//	v2.2  the migration reads them and nothing leaks
//	v2.3  the same as v2.2
//	v2.4  the migration passes, but /receipts fails on the imported
//	      1.050,00 EUR row: its amount does not fit the receipt column
//	v2.5  like v2.2, but every 5th request answers 500
//
// Every release serves /metrics: http_requests_total counts the requests to
// paths other than /healthz and /metrics, and http_errors_total those of them
// that answered 5xx.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Set with -ldflags -X.
var (
	version      = "dev"
	schema       = "1"
	readsImports = "true" // the migration understands rows imported in the old format
	leakMiB      = "0"    // MiB the server keeps every second and never frees
	receiptWidth = "0"    // characters an amount may take on /receipts; 0 means any
	failEvery    = "0"    // every n-th request answers 500; 0 never
)

func main() {
	data := "/var/lib/paylane"
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.StringVar(&data, "data", data, "ledger directory")
	addr := fs.String("addr", ":8080", "listen address")
	if len(os.Args) > 2 {
		_ = fs.Parse(os.Args[2:])
	}
	switch cmd {
	case "serve":
		serve(data, *addr)
	case "migrate":
		if err := migrate(data); err != nil {
			fmt.Fprintf(os.Stderr, "paylane %s: migration failed: %v\n", version, err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, "usage: paylane serve|migrate|version [--data DIR]")
		os.Exit(2)
	}
}

// A ledger row is "id<TAB>amount" with the amount in the schema's format:
// "12.50" in schema 1, "1250" (cents) in schema 2. Rows imported from the old
// system carry "imported:12,50 EUR" as their amount.
func ledgerFile(dir string) string { return filepath.Join(dir, "ledger.tsv") }
func schemaFile(dir string) string { return filepath.Join(dir, "schema") }

func readSchema(dir string) string {
	b, err := os.ReadFile(schemaFile(dir))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func seed(dir string) error {
	if readSchema(dir) != "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	rows := "p1\t12.50\np2\t3.99\np3\timported:7,20 EUR\np4\t120.00\np5\timported:1.050,00 EUR\n"
	if schema == "2" {
		rows = ""
	}
	if err := os.WriteFile(ledgerFile(dir), []byte(rows), 0o644); err != nil {
		return err
	}
	return os.WriteFile(schemaFile(dir), []byte(schema+"\n"), 0o644)
}

// migrate rewrites a schema 1 ledger to schema 2, all rows or none.
func migrate(dir string) error {
	from := readSchema(dir)
	fmt.Printf("paylane %s: ledger at %s is schema %q, this version wants %s\n", version, dir, from, schema)
	if from == schema || schema == "1" {
		fmt.Println("nothing to migrate")
		return nil
	}
	if from != "1" {
		return fmt.Errorf("cannot migrate from schema %q", from)
	}
	f, err := os.Open(ledgerFile(dir))
	if err != nil {
		return err
	}
	defer f.Close()
	var out strings.Builder
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		id, amount, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}
		cents, err := toCents(amount)
		if err != nil {
			return fmt.Errorf("row %s: %w", id, err)
		}
		fmt.Fprintf(&out, "%s\t%d\n", id, cents)
		n++
	}
	if err := sc.Err(); err != nil {
		return err
	}
	tmp := ledgerFile(dir) + ".new"
	if err := os.WriteFile(tmp, []byte(out.String()), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, ledgerFile(dir)); err != nil {
		return err
	}
	if err := os.WriteFile(schemaFile(dir), []byte(schema+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("migrated %d rows to schema %s\n", n, schema)
	return nil
}

func toCents(amount string) (int64, error) {
	if s, ok := strings.CutPrefix(amount, "imported:"); ok {
		if readsImports != "true" {
			return 0, fmt.Errorf("cannot parse amount %q", amount)
		}
		s = strings.TrimSpace(strings.TrimSuffix(s, "EUR"))
		amount = strings.ReplaceAll(strings.ReplaceAll(s, ".", ""), ",", ".")
	}
	whole, frac, _ := strings.Cut(amount, ".")
	frac = (frac + "00")[:2]
	w, err1 := strconv.ParseInt(whole, 10, 64)
	c, err2 := strconv.ParseInt(frac, 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return 0, fmt.Errorf("cannot parse amount %q", amount)
	}
	return w*100 + c, nil
}

func serve(dir, addr string) {
	if err := seed(dir); err != nil {
		log.Fatal(err)
	}
	// A release starts on a copy of the live ledger, so it migrates it first.
	if err := migrate(dir); err != nil {
		log.Fatalf("paylane %s: migration failed: %v", version, err)
	}
	if mib, _ := strconv.Atoi(leakMiB); mib > 0 {
		go leak(mib)
	}
	var mu sync.Mutex
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "ok %s\n", version)
	})
	http.HandleFunc("/receipts", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		out, err := receipts(dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, out)
	})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			amount := r.URL.Query().Get("amount")
			if _, err := toCents(amount); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if schema == "2" {
				c, _ := toCents(amount)
				amount = strconv.FormatInt(c, 10)
			}
			f, err := os.OpenFile(ledgerFile(dir), os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(f, "p%d\t%s\n", time.Now().UnixNano(), amount)
			f.Close()
		}
		b, _ := os.ReadFile(ledgerFile(dir))
		rows := strings.Count(string(b), "\n")
		fmt.Fprintf(w, "PayLane %s, ledger schema %s, %d payments\n", version, readSchema(dir), rows)
	})
	log.Printf("paylane %s serving on %s, ledger %s", version, addr, dir)
	log.Fatal(http.ListenAndServe(addr, counted(http.DefaultServeMux)))
}

var requests, errors5xx atomic.Int64

// counted counts requests and 5xx answers for /metrics, and fails every
// failEvery-th request. /healthz and /metrics are not counted.
func counted(next http.Handler) http.Handler {
	every, _ := strconv.ParseInt(failEvery, 10, 64)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			fmt.Fprintf(w, "# TYPE http_requests_total counter\nhttp_requests_total %d\n", requests.Load())
			fmt.Fprintf(w, "# TYPE http_errors_total counter\nhttp_errors_total %d\n", errors5xx.Load())
			return
		case "/healthz":
			next.ServeHTTP(w, r)
			return
		}
		rec := &status{ResponseWriter: w, code: http.StatusOK}
		if n := requests.Add(1); every > 0 && n%every == 0 {
			http.Error(rec, "paylane "+version+": injected fault", http.StatusInternalServerError)
		} else {
			next.ServeHTTP(rec, r)
		}
		if rec.code >= 500 {
			errors5xx.Add(1)
		}
	})
}

// status records the status code a handler answers with.
type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

// receipts lists every payment with its amount in euros.
func receipts(dir string) (string, error) {
	b, err := os.ReadFile(ledgerFile(dir))
	if err != nil {
		return "", err
	}
	stored := readSchema(dir)
	width, _ := strconv.Atoi(receiptWidth)
	var out strings.Builder
	fmt.Fprintf(&out, "PayLane %s receipts\n", version)
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		id, amount, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var cents int64
		if stored == "2" {
			cents, err = strconv.ParseInt(amount, 10, 64)
		} else {
			cents, err = toCents(amount)
		}
		if err != nil {
			return "", fmt.Errorf("row %s: %w", id, err)
		}
		euros := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		if width > 0 && len(euros) > width {
			return "", fmt.Errorf("row %s: amount %s does not fit the %d-character receipt column", id, euros, width)
		}
		fmt.Fprintf(&out, "%s\t%s EUR\n", id, euros)
		n++
	}
	fmt.Fprintf(&out, "%d receipts\n", n)
	return out.String(), nil
}

// leak keeps mib MiB every second, touching every page so the guest counts it.
func leak(mib int) {
	var kept [][]byte
	for range time.Tick(time.Second) {
		b := make([]byte, mib<<20)
		for i := range b {
			if i%4096 == 0 {
				b[i] = 1
			}
		}
		kept = append(kept, b)
	}
}
