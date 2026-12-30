package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	networkpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/network"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// rehearse forks the live machine onto a network of its own with no egress,
// runs the rehearse command in the fork, and removes the fork.
func (r *run) rehearse(ctx context.Context) error {
	spec := r.spec.Rehearse
	if spec == nil {
		return errors.New("rehearse is not configured in the app spec")
	}
	live, err := r.live(ctx)
	if err != nil {
		return err
	}
	if live == "" {
		r.log.Info("No live machine yet, so there is no state to rehearse against. Skipping.")
		return nil
	}
	name := r.spec.Name + "-rehearse-" + r.short()
	labels := r.deploymentLabels(purposeRehearse)

	// What a crashed earlier run left is removed first, and everything is removed after.
	if err := r.removeLabelled(ctx, labels); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		if err := r.removeLabelled(cctx, labels); err != nil {
			r.log.Errorf("Removing the fork: %v", err)
			return
		}
		r.log.Info("Removed the fork, its disks, its point and its network")
	}()

	pt, err := r.capture(ctx, live, name, labels)
	if err != nil {
		return err
	}
	r.log.Infof("Captured point %s of the live machine %s", pt.GetId(), live)
	network, err := r.ensureNetwork(ctx, name, labels)
	if err != nil {
		return err
	}
	fork, err := r.fork(ctx, pt, network, denyAll(), name, labels)
	if err != nil {
		return err
	}
	r.log.Infof("Forked it as %s on the isolated network %s (egress: none)", fork.GetId(), network)

	ectx, cancel := context.WithTimeout(ctx, spec.timeout())
	defer cancel()
	r.log.Infof("Running %q in the fork", strings.Join(spec.Command, " "))
	res, err := r.exec(ectx, fork.GetId(), spec.Command)
	if res.output != "" {
		_, _ = r.log.Write([]byte(res.output))
	}
	if err != nil {
		return err
	}
	if !res.ok() {
		return fmt.Errorf("rehearsal failed: %s", res)
	}
	r.log.Successf("Rehearsal passed against a copy of live state (%s)", res)
	return nil
}

// removeLabelled removes every machine, disk, point and network carrying labels.
func (r *run) removeLabelled(ctx context.Context, labels map[string]string) error {
	match := &vxmachinepb.Matching{Labels: labels}
	var errs []error
	ms, err := r.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: match})
	if err != nil {
		return fmt.Errorf("list machines: %w", err)
	}
	for _, m := range ms.GetMachines() {
		errs = append(errs, r.removeMachine(ctx, m.GetId()))
	}
	ds, err := r.vx.Disk.List(ctx, &diskpb.ListRequest{Matching: match})
	if err != nil {
		return fmt.Errorf("list disks: %w", err)
	}
	for _, d := range ds.GetDisks() {
		if _, err := r.vx.Disk.Remove(ctx, &diskpb.RemoveRequest{Disk: d.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove disk %s: %w", d.GetId(), err))
		}
	}
	ps, err := r.vx.Point.List(ctx, &pointpb.ListRequest{Matching: match})
	if err != nil {
		return fmt.Errorf("list points: %w", err)
	}
	for _, p := range ps.GetPoints() {
		if _, err := r.vx.Point.Remove(ctx, &pointpb.RemoveRequest{Point: p.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove point %s: %w", p.GetId(), err))
		}
	}
	ns, err := r.vx.Network.List(ctx, &networkpb.ListRequest{Matching: match})
	if err != nil {
		return fmt.Errorf("list networks: %w", err)
	}
	for _, n := range ns.GetNetworks() {
		if _, err := r.vx.Network.Remove(ctx, &networkpb.RemoveRequest{Network: n.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove network %s: %w", n.GetId(), err))
		}
	}
	return errors.Join(errs...)
}

// point captures the live machine and records the point for VIRTAX_ROLLBACK.
func (r *run) point(ctx context.Context) error {
	if id, ok, err := r.meta.GetDeploymentPluginMetadata(ctx, metaPoint); err != nil {
		return fmt.Errorf("read recorded point: %w", err)
	} else if ok && id != "" {
		if _, err := r.waitPoint(ctx, id); err == nil {
			r.log.Infof("Point %s is already recorded for rollback", id)
			return nil
		}
	}
	live, err := r.live(ctx)
	if err != nil {
		return err
	}
	if live == "" {
		r.log.Info("No live machine yet: nothing to capture. Skipping.")
		return nil
	}
	pt, err := r.capture(ctx, live, r.spec.Name+"-before-"+r.short(), r.deploymentLabels(purposeRollback))
	if err != nil {
		return err
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaPoint, pt.GetId()); err != nil {
		return fmt.Errorf("record point: %w", err)
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, live); err != nil {
		return fmt.Errorf("record live machine: %w", err)
	}
	r.log.Successf("Captured point %s of %s for rollback", pt.GetId(), live)
	return nil
}

// canary starts the new version behind its own public port and checks it for
// the configured duration. A virtax port routes to one machine, so the canary
// gets a separate port rather than a share of the main one.
func (r *run) canary(ctx context.Context) error {
	c := r.spec.Canary
	if c == nil {
		return errors.New("canary is not configured in the app spec")
	}
	m, err := r.candidate(ctx)
	if err != nil {
		return err
	}
	p, err := r.route(ctx, portCanary, m.GetId())
	if err != nil {
		return err
	}
	r.log.Infof("Canary port %s:%d routes to %s", p.GetAddress(), p.GetPort(), m.GetId())

	addr := net.JoinHostPort(p.GetAddress(), strconv.Itoa(int(p.GetPort())))
	end := time.Now().Add(c.duration())
	for n := 1; ; n++ {
		if err := r.check(ctx, c, m.GetId(), addr); err != nil {
			return fmt.Errorf("check %d: %w", n, err)
		}
		if !time.Now().Before(end) {
			r.log.Successf("Canary passed %d checks over %s", n, c.duration())
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.interval()):
		}
	}
}

func (r *run) check(ctx context.Context, c *CanarySpec, machine, addr string) error {
	if c.HTTPPath != "" {
		url := "http://" + addr + c.HTTPPath
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return fmt.Errorf("GET %s: %w", url, err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("GET %s: %s", url, resp.Status)
		}
	}
	if len(c.Command) > 0 {
		res, err := r.exec(ctx, machine, c.Command)
		if err != nil {
			return err
		}
		if !res.ok() {
			return fmt.Errorf("%q: %s: %s", strings.Join(c.Command, " "), res, strings.TrimSpace(res.output))
		}
	}
	if c.MaxMemoryMiB > 0 {
		res, err := r.exec(ctx, machine, []string{"cat", "/proc/meminfo"})
		if err != nil {
			return err
		}
		used, err := usedMiB(res.output)
		if err != nil {
			return err
		}
		if used > c.MaxMemoryMiB {
			return fmt.Errorf("memory %d MiB is over the %d MiB limit", used, c.MaxMemoryMiB)
		}
		r.log.Infof("Memory %d MiB of at most %d MiB", used, c.MaxMemoryMiB)
	}
	return nil
}

// usedMiB is MemTotal - MemAvailable from /proc/meminfo.
func usedMiB(meminfo string) (uint64, error) {
	kb := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(meminfo))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 {
			if v, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				kb[strings.TrimSuffix(f[0], ":")] = v
			}
		}
	}
	total, ok1 := kb["MemTotal"]
	avail, ok2 := kb["MemAvailable"]
	if !ok1 || !ok2 || avail > total {
		return 0, errors.New("cannot read MemTotal and MemAvailable from /proc/meminfo")
	}
	return (total - avail) / 1024, nil
}

// promote routes the main port to the new version and removes the old machine.
func (r *run) promote(ctx context.Context) error {
	m, err := r.candidate(ctx)
	if err != nil {
		return err
	}
	old, err := r.live(ctx)
	if err != nil {
		return err
	}
	p, err := r.route(ctx, portMain, m.GetId())
	if err != nil {
		return err
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, m.GetId()); err != nil {
		return fmt.Errorf("record live machine: %w", err)
	}
	r.log.Successf("Main port %s:%d routes to %s", p.GetAddress(), p.GetPort(), m.GetId())
	if old != "" && old != m.GetId() {
		if err := r.removeMachine(ctx, old); err != nil {
			return err
		}
		r.log.Infof("Removed the old machine %s", old)
	}
	return nil
}

// rollback puts the main port back on the old version. When the new version
// never took the main port, the old machine still serves and only the new one
// is removed. Otherwise a machine is started from the recorded point.
func (r *run) rollback(ctx context.Context) error {
	start := time.Now()
	cand, err := r.findMachine(ctx, r.deploymentLabels(purposeRelease))
	if err != nil {
		return err
	}
	live, err := r.live(ctx)
	if err != nil {
		return err
	}
	if cand != nil && live == cand.GetId() {
		id, ok, err := r.meta.GetDeploymentPluginMetadata(ctx, metaPoint)
		if err != nil {
			return fmt.Errorf("read recorded point: %w", err)
		}
		if !ok || id == "" {
			return errors.New("the new version serves the main port and no point was recorded; leaving it in place")
		}
		pt, err := r.waitPoint(ctx, id)
		if err != nil {
			return err
		}
		labels := r.deploymentLabels(purposeRestore)
		restored, err := r.findMachine(ctx, labels)
		if err != nil {
			return err
		}
		if restored == nil {
			network, err := r.appNetwork(ctx)
			if err != nil {
				return err
			}
			if restored, err = r.fork(ctx, pt, network, nil, r.spec.Name+"-restore-"+r.short(), labels); err != nil {
				return err
			}
		}
		if _, err := r.route(ctx, portMain, restored.GetId()); err != nil {
			return err
		}
		if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, restored.GetId()); err != nil {
			return fmt.Errorf("record live machine: %w", err)
		}
		r.log.Successf("Restored point %s as %s and routed the main port to it in %s",
			id, restored.GetId(), time.Since(start).Round(time.Millisecond))
	} else {
		r.log.Infof("The main port still routes to %q: the new version never served it", live)
	}
	if cand != nil {
		if err := r.removeMachine(ctx, cand.GetId()); err != nil {
			return err
		}
		r.log.Infof("Removed the new machine %s", cand.GetId())
	}
	return nil
}
