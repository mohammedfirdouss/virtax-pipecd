//go:build ignore

// Build inside a pipecd v0.57.0 checkout (it uses pipecd's internal packages):
//
//	cp cpinit.go $PIPECD/ && cd $PIPECD && GOTOOLCHAIN=go1.26.2 GOOS=linux GOARCH=amd64 go build -o cpinit cpinit.go

// cpinit: bootstrap helper for a local PipeCD control plane.
//
//	cpinit hash < password            -> bcrypt hash
//	cpinit init ADDR PROJECT USER PWFILE OUTDIR
//	  logs in as static admin, registers a piped and an API key,
//	  writes OUTDIR/{piped-id,piped-key,api-key} (0600).
//	cpinit addapp ADDR PROJECT USER PWFILE PIPED_ID NAME APP_DIR
//	cpinit delapp ADDR PROJECT USER PWFILE APP_ID
//	  registers a pipedv1 app from repo "apps" with deploy target virtax/virtax
//	  (pipectl cannot set plugin deploy targets).
package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/pipe-cd/pipecd/pkg/app/server/service/webservice"
	"github.com/pipe-cd/pipecd/pkg/model"
)

func die(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }

func main() {
	switch os.Args[1] {
	case "hash":
		pw, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		h, err := bcrypt.GenerateFromPassword([]byte(strings.TrimSpace(pw)), 10)
		if err != nil {
			die(err)
		}
		fmt.Println(string(h))
	case "init":
		ctx, ws := login(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		out := os.Args[6]
		p, err := ws.RegisterPiped(ctx, &webservice.RegisterPipedRequest{Name: "virtax", Desc: "piped for virtax plugin"})
		if err != nil {
			die(err)
		}
		k, err := ws.GenerateAPIKey(ctx, &webservice.GenerateAPIKeyRequest{Name: "pipectl", Role: model.APIKey_READ_WRITE})
		if err != nil {
			die(err)
		}
		for name, v := range map[string]string{"piped-id": p.Id, "piped-key": p.Key, "api-key": k.Key} {
			if err := os.WriteFile(filepath.Join(out, name), []byte(v), 0o600); err != nil {
				die(err)
			}
		}
		fmt.Println("piped id:", p.Id)
	case "addapp":
		ctx, ws := login(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		r, err := ws.AddApplication(ctx, &webservice.AddApplicationRequest{
			Name: os.Args[7], PipedId: os.Args[6],
			GitPath:               &model.ApplicationGitPath{Repo: &model.ApplicationGitRepository{Id: "apps"}, Path: os.Args[8], ConfigFilename: "app.pipecd.yaml"},
			DeployTargetsByPlugin: map[string]*model.DeployTargets{"virtax": {DeployTargets: []string{"virtax"}}},
		})
		if err != nil {
			die(err)
		}
		fmt.Println("application id:", r.ApplicationId)
	case "delapp":
		ctx, ws := login(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		if _, err := ws.DeleteApplication(ctx, &webservice.DeleteApplicationRequest{ApplicationId: os.Args[6]}); err != nil {
			die(err)
		}
	}
}

func login(addr, project, user, pwFile string) (context.Context, webservice.WebServiceClient) {
	pw, err := os.ReadFile(pwFile)
	if err != nil {
		die(err)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.PostForm("http://"+addr+"/auth/login/static", url.Values{
		"project": {project}, "username": {user}, "password": {strings.TrimSpace(string(pw))}})
	if err != nil {
		die(err)
	}
	var token string
	for _, ck := range resp.Cookies() {
		if ck.Name == "token" {
			token = ck.Value
		}
	}
	if token == "" {
		die(fmt.Errorf("login failed: %s", resp.Status))
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		die(err)
	}
	return metadata.AppendToOutgoingContext(context.Background(), "cookie", "token="+token), webservice.NewWebServiceClient(conn)
}
