package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	networkpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/network"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	portpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/port"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// rehearse boots the new version's image in a machine of its own, with a
// copy of the live machine's data disk, on a fresh network that lets nothing
// out, and runs the rehearse command there. With rehearse.smoke it then
// serves the new version on that migrated copy and checks it over HTTP. The
// live machine is only captured, never changed. Everything the stage made is
// removed after.
func (r *run) rehearse(ctx context.Context) error {
	spec := r.spec.Rehearse
	if spec == nil {
		return errors.New("rehearse is not configured in the app spec")
	}
	if r.spec.Data == nil {
		return errors.New("rehearse needs data.mountAt in the app spec")
	}
	live, err := r.live(ctx)
	if err != nil {
		return err
	}
	if live == "" {
		r.log.Info("No live machine yet, so there is no data to rehearse against. Skipping.")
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
			r.log.Errorf("Removing the rehearsal: %v", err)
			return
		}
		r.log.Info("Removed the rehearsal machine, its disks, the point and the network")
	}()

	pt, err := r.capture(ctx, live, name, labels)
	if err != nil {
		return err
	}
	r.log.Infof("Captured point %s of the live machine %s%s", pt.GetId(), live, r.where(ctx, live))
	data, err := r.copyData(ctx, pt, name, labels)
	if err != nil {
		return err
	}
	r.log.Infof("Copied the live data disk to %s", data[0].GetBlock().GetDisk())
	network, err := r.ensureNetwork(ctx, name, labels)
	if err != nil {
		return err
	}
	// The machine idles rather than serving, so only the command touches the data.
	// Args are set too: virtax appends the image's CMD to a command given alone.
	// sleep ignores TERM, so without KILL each stop waits out virtax's 10s grace.
	kill := "KILL"
	idle := &vxmachinepb.Run{Command: []string{"sleep"}, Args: []string{"1000000000"}, StopSignal: &kill}
	m, err := r.createFromImage(ctx, name, labels, idle, append([]*vxmachinepb.Device{netDevice(network, noEgress())}, data...))
	if err != nil {
		return err
	}
	if err := r.waitPhase(ctx, m.GetId(), vxmachinepb.Phase_PHASE_RUNNING); err != nil {
		return err
	}
	r.log.Infof("Booted %s%s from the new version %s on the sealed network %s (egress: none), live data at %s",
		m.GetId(), r.where(ctx, m.GetId()), r.spec.Image, network, r.spec.Data.MountAt)
	if err := r.waitMounted(ctx, m.GetId(), r.spec.Data.MountAt); err != nil {
		return err
	}

	ectx, cancel := context.WithTimeout(ctx, spec.timeout())
	defer cancel()
	r.log.Infof("Running %q in the new version", strings.Join(spec.Command, " "))
	res, err := r.exec(ectx, m.GetId(), spec.Command)
	if res.output != "" {
		_, _ = r.log.Write([]byte(res.output))
	}
	if err != nil {
		return err
	}
	if !res.ok() {
		return fmt.Errorf("rehearsal failed: %s", res)
	}
	if len(spec.Smoke) == 0 {
		r.log.Successf("Rehearsal of %s passed against a copy of live data (%s)", r.spec.Image, res)
		return nil
	}
	r.log.Infof("The rehearse command passed (%s)", res)
	return r.dressRehearse(ctx, m.GetId(), name, labels, network, data)
}

// dressRehearse starts the new version serving on the copy the rehearse
// command just migrated, still on the sealed network, and sends it
// rehearse.smoke. virtax cannot restart a machine with other args, so the
// idle machine is removed, which leaves its disks, and a second machine
// starts from a fresh boot disk with the migrated data disk.
func (r *run) dressRehearse(ctx context.Context, idle, name string, labels map[string]string, network string, data []*vxmachinepb.Device) error {
	spec := r.spec.Rehearse
	// The idle machine is stopped with KILL, so what the command wrote is
	// flushed first or it could be lost from the data disk.
	if res, err := r.exec(ctx, idle, []string{"sync"}); err != nil || !res.ok() {
		return fmt.Errorf("flush the migrated data in %s: %v %s", idle, err, res)
	}
	if _, err := r.vx.Machine.Stop(ctx, &machinepb.StopRequest{Machine: idle}); err != nil {
		return fmt.Errorf("stop %s: %w", idle, err)
	}
	if err := r.waitPhase(ctx, idle, vxmachinepb.Phase_PHASE_STOPPED); err != nil {
		return err
	}
	// The old boot disk stays labelled and goes with the rest at the end.
	if _, err := r.vx.Machine.Remove(ctx, &machinepb.RemoveRequest{Machine: idle}); err != nil {
		return fmt.Errorf("remove %s: %w", idle, err)
	}
	m, err := r.createFromImage(ctx, name+"-serve", labels, &vxmachinepb.Run{Args: r.spec.Args},
		append([]*vxmachinepb.Device{netDevice(network, noEgress())}, data...))
	if err != nil {
		return err
	}
	if err := r.waitPhase(ctx, m.GetId(), vxmachinepb.Phase_PHASE_RUNNING); err != nil {
		return err
	}
	r.log.Infof("Started %s%s serving the new version on the migrated copy, on the sealed network (egress: none)", m.GetId(), r.where(ctx, m.GetId()))

	ctx, cancel := context.WithTimeout(ctx, spec.timeout())
	defer cancel()
	for i, c := range spec.Smoke {
		resp, body, err := r.smokeRequest(ctx, m.GetId(), c, i == 0)
		if err != nil {
			return fmt.Errorf("dress rehearsal failed: %s %s: %w", c.method(), c.Path, err)
		}
		if resp.StatusCode != c.status() {
			r.log.Errorf("%s %s answered %s: %s", c.method(), c.Path, resp.Status, excerpt(body))
			return fmt.Errorf("dress rehearsal failed: %s %s answered %s, want %d", c.method(), c.Path, resp.Status, c.status())
		}
		if c.Contains != "" && !strings.Contains(body, c.Contains) {
			r.log.Errorf("%s %s answered %s: %s", c.method(), c.Path, resp.Status, excerpt(body))
			return fmt.Errorf("dress rehearsal failed: %s %s answered without %q in the body", c.method(), c.Path, c.Contains)
		}
		r.log.Infof("%s %s: %s", c.method(), c.Path, resp.Status)
	}
	r.log.Successf("Dress rehearsal of %s passed: the migration and %d requests against a copy of live data", r.spec.Image, len(spec.Smoke))
	return nil
}

// smokeRequest sends c to the app and reads the answer. When first is set,
// it retries until the app answers at all, since the app is still starting.
func (r *run) smokeRequest(ctx context.Context, machine string, c SmokeCheck, first bool) (*http.Response, string, error) {
	for {
		resp, err := r.httpRequest(ctx, machine, c.method(), c.Path)
		if err == nil {
			defer resp.Body.Close()
			b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return resp, string(b), err
		}
		if !first {
			return nil, "", err
		}
		if m, gerr := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: machine}); gerr == nil && m.GetPhase() != vxmachinepb.Phase_PHASE_RUNNING {
			return nil, "", fmt.Errorf("the new version stopped (%s) before it answered: %w", m.GetPhase(), err)
		}
		select {
		case <-ctx.Done():
			return nil, "", fmt.Errorf("the app did not answer: %w (last try: %v)", ctx.Err(), err)
		case <-time.After(pollInterval):
		}
	}
}

// excerpt is the start of an answer's body, for the stage log.
func excerpt(body string) string {
	body = strings.TrimSpace(body)
	if len(body) > 200 {
		return body[:200] + "..."
	}
	return body
}

// waitMounted waits until the guest has mounted a disk at path.
func (r *run) waitMounted(ctx context.Context, machine, path string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for {
		mounts, err := r.readFile(ctx, machine, "/proc/mounts")
		if err != nil {
			return err
		}
		if strings.Contains(mounts, " "+path+" ") {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s was not mounted in %s: %w", path, machine, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// removeLabelled removes every machine, disk, point and network carrying
// labels. Disks that a worker still holds come last, so that waiting for them
// leaves nothing else behind.
func (r *run) removeLabelled(ctx context.Context, labels map[string]string) error {
	match := &vxmachinepb.Matching{Labels: labels}
	var errs []error
	var disks []string
	ms, err := r.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: match})
	if err != nil {
		return fmt.Errorf("list machines: %w", err)
	}
	for _, m := range ms.GetMachines() {
		left, err := r.removeMachineOnly(ctx, m.GetId())
		errs = append(errs, err)
		disks = append(disks, left...)
	}
	ds, err := r.vx.Disk.List(ctx, &diskpb.ListRequest{Matching: match})
	if err != nil {
		errs = append(errs, fmt.Errorf("list disks: %w", err))
	}
	for _, d := range ds.GetDisks() {
		if !slices.Contains(disks, d.GetId()) {
			disks = append(disks, d.GetId())
		}
	}
	held, err := r.tryRemoveDisks(ctx, disks)
	errs = append(errs, err)
	ps, err := r.vx.Point.List(ctx, &pointpb.ListRequest{Matching: match})
	if err != nil {
		errs = append(errs, fmt.Errorf("list points: %w", err))
	}
	for _, p := range ps.GetPoints() {
		if _, err := r.vx.Point.Remove(ctx, &pointpb.RemoveRequest{Point: p.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove point %s: %w", p.GetId(), err))
		}
	}
	ns, err := r.vx.Network.List(ctx, &networkpb.ListRequest{Matching: match})
	if err != nil {
		errs = append(errs, fmt.Errorf("list networks: %w", err))
	}
	for _, n := range ns.GetNetworks() {
		if _, err := r.vx.Network.Remove(ctx, &networkpb.RemoveRequest{Network: n.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove network %s: %w", n.GetId(), err))
		}
	}
	errs = append(errs, r.removeHeldDisks(ctx, held))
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
	labels := r.deploymentLabels(purposeRollback)
	if v, err := r.versionOf(ctx, live); err != nil {
		return err
	} else if v != "" {
		labels[labelVersion] = v
	}
	pt, err := r.capture(ctx, live, r.spec.Name+"-before-"+r.short(), labels)
	if err != nil {
		return err
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaPoint, pt.GetId()); err != nil {
		return fmt.Errorf("record point: %w", err)
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, live); err != nil {
		return fmt.Errorf("record live machine: %w", err)
	}
	r.log.Successf("Captured point %s of %s%s (version %q) for rollback", pt.GetId(), live, r.where(ctx, live), labels[labelVersion])
	return nil
}

// versionOf is the version machine runs: its version label or, for a machine
// made before versions were labelled, the image of the running deployment.
func (r *run) versionOf(ctx context.Context, machine string) (string, error) {
	m, err := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: machine})
	if err != nil {
		return "", fmt.Errorf("get %s: %w", machine, err)
	}
	if v := m.GetLabels()[labelVersion]; v != "" {
		return v, nil
	}
	if r.runningImage != "" {
		return imageTag(r.runningImage), nil
	}
	return "", nil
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
	if err := r.waitListening(ctx, m.GetId()); err != nil {
		return err
	}
	p, err := r.route(ctx, portCanary, m.GetId())
	if err != nil {
		return err
	}
	r.log.Infof("Canary port %s:%d routes to %s%s", p.GetAddress(), p.GetPort(), m.GetId(), r.where(ctx, m.GetId()))

	var rate *errorWindow
	if c.ErrorRate != nil {
		if rate, err = r.startErrorRate(ctx, c.ErrorRate, m.GetId()); err != nil {
			return err
		}
	}
	end := time.Now().Add(c.duration())
	for n := 1; ; n++ {
		if err := r.check(ctx, c, m.GetId()); err != nil {
			return fmt.Errorf("check %d: %w", n, err)
		}
		last := !time.Now().Before(end)
		if rate != nil {
			if err := rate.check(ctx, last); err != nil {
				return fmt.Errorf("check %d: %w", n, err)
			}
		}
		if last {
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

// checkTimeout bounds one round of canary checks, so a hung check fails the
// canary instead of running past its duration.
const checkTimeout = 30 * time.Second

func (r *run) check(ctx context.Context, c *CanarySpec, machine string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if c.HTTPPath != "" {
		resp, err := r.httpGet(ctx, machine, c.HTTPPath)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("GET %s: %s", c.HTTPPath, resp.Status)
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
		meminfo, err := r.readFile(ctx, machine, "/proc/meminfo")
		if err != nil {
			return err
		}
		used, err := usedMiB(meminfo)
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
	if err := r.waitListening(ctx, m.GetId()); err != nil {
		return err
	}
	old, err := r.live(ctx)
	if err != nil {
		return err
	}
	return r.takeOver(ctx, m.GetId(), old)
}

// takeOver routes the main port to machine, removes old and every other
// machine it replaced, releases the canary port and prunes rollback points.
func (r *run) takeOver(ctx context.Context, machine, old string) error {
	p, err := r.route(ctx, portMain, machine)
	if err != nil {
		return err
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, machine); err != nil {
		return fmt.Errorf("record live machine: %w", err)
	}
	r.log.Successf("Main port %s:%d routes to %s%s", p.GetAddress(), p.GetPort(), machine, r.where(ctx, machine))
	if old != "" && old != machine {
		on := r.where(ctx, old)
		if err := r.removeMachine(ctx, old); err != nil {
			return err
		}
		r.log.Infof("Removed the old machine %s%s", old, on)
	}
	// A run that died after routing and before removing the old machine left
	// it running; on a rerun it is no longer live, so find it by its labels.
	if err := r.removeReplaced(ctx, machine); err != nil {
		return err
	}
	if err := r.releasePort(ctx, portCanary); err != nil {
		return err
	}
	return r.pruneRollbackPoints(ctx)
}

// removeReplaced removes the app's release and restore machines other than keep.
func (r *run) removeReplaced(ctx context.Context, keep string) error {
	for _, purpose := range []string{purposeRelease, purposeRestore} {
		ms, err := r.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: &vxmachinepb.Matching{Labels: r.labels(labelPurpose, purpose)}})
		if err != nil {
			return fmt.Errorf("list machines: %w", err)
		}
		for _, x := range ms.GetMachines() {
			if x.GetId() == keep {
				continue
			}
			if err := r.removeMachine(ctx, x.GetId()); err != nil {
				return err
			}
			r.log.Infof("Removed the replaced machine %s", x.GetId())
		}
	}
	return nil
}

// releasePort gives back the app's port of this role, if it has one. The
// canary port is released once a release ends, so it never routes to the
// live machine and the next canary allocates its own.
func (r *run) releasePort(ctx context.Context, role string) error {
	p, err := r.findPort(ctx, role)
	if err != nil || p == nil {
		return err
	}
	if _, err := r.vx.Port.Release(ctx, &portpb.ReleaseRequest{Port: p.GetId()}); err != nil && !notFound(err) {
		return fmt.Errorf("release %s port: %w", role, err)
	}
	r.log.Infof("Released the %s port %s:%d", role, p.GetAddress(), p.GetPort())
	return nil
}

// rollbackPoints is the app's rollback points, this deployment's first, then
// newest first.
func (r *run) rollbackPoints(ctx context.Context) ([]*vxmachinepb.Point, error) {
	a, err := r.vx.Point.List(ctx, &pointpb.ListRequest{Matching: &vxmachinepb.Matching{Labels: r.labels(labelPurpose, purposeRollback)}})
	if err != nil {
		return nil, fmt.Errorf("list rollback points: %w", err)
	}
	ps := a.GetPoints()
	slices.SortStableFunc(ps, func(a, b *vxmachinepb.Point) int {
		ownA, ownB := a.GetLabels()[labelDeployment] == r.deployment, b.GetLabels()[labelDeployment] == r.deployment
		if ownA != ownB {
			if ownA {
				return -1
			}
			return 1
		}
		return b.GetMade().AsTime().Compare(a.GetMade().AsTime())
	})
	return ps, nil
}

// pruneRollbackPoints keeps the newest rollback point of each of the newest
// keepPoints versions, this deployment's point always among them so it can
// still be rolled back, and removes the rest. Failed releases also capture a
// point, so counting points instead of versions would let repeats of one
// version push out the earlier versions that VIRTAX_RESTORE should reach.
func (r *run) pruneRollbackPoints(ctx context.Context) error {
	ps, err := r.rollbackPoints(ctx)
	if err != nil {
		return err
	}
	keep := r.spec.keepPoints()
	seen := map[string]bool{}
	var errs []error
	for i, p := range ps {
		v := p.GetLabels()[labelVersion]
		own := i == 0 && p.GetLabels()[labelDeployment] == r.deployment
		if own || (v != "" && !seen[v] && len(seen) < keep) || (v == "" && !seen[p.GetId()] && len(seen) < keep) {
			if v == "" {
				v = p.GetId() // an unlabelled point is its own version
			}
			seen[v] = true
			continue
		}
		if _, err := r.vx.Point.Remove(ctx, &pointpb.RemoveRequest{Point: p.GetId()}); err != nil && !notFound(err) {
			errs = append(errs, fmt.Errorf("remove point %s: %w", p.GetId(), err))
			continue
		}
		r.log.Infof("Removed the rollback point %s (version %q, deployment %s): the newest point of %d versions is kept",
			p.GetId(), p.GetLabels()[labelVersion], p.GetLabels()[labelDeployment], keep)
	}
	return errors.Join(errs...)
}

// restore brings back an earlier release: it starts this deployment's release
// machine from the newest kept rollback point of the version in image, routes
// the main port to it and removes the machine it replaces. The machine runs
// what the point holds, its data disk included, so writes made after that
// point are not in it.
func (r *run) restore(ctx context.Context) error {
	start := time.Now()
	version := imageTag(r.spec.Image)
	old, err := r.live(ctx)
	if err != nil {
		return err
	}
	labels := r.deploymentLabels(purposeRelease)
	m, err := r.findMachine(ctx, labels)
	if err != nil {
		return err
	}
	var id, on string
	if m == nil {
		pt, err := r.restorePoint(ctx, version)
		if err != nil {
			return err
		}
		id = pt.GetId()
		if err := r.meta.PutDeploymentPluginMetadata(ctx, metaRestored, id); err != nil {
			return fmt.Errorf("record restored point: %w", err)
		}
		network, err := r.appNetwork(ctx)
		if err != nil {
			return err
		}
		labels[labelVersion] = version
		forkStart := time.Now()
		if m, err = r.fork(ctx, pt, network, nil, r.spec.Name+"-"+r.short(), labels); err != nil {
			return err
		}
		took := time.Since(forkStart)
		on = r.where(ctx, m.GetId())
		r.log.Infof("Started %s%s from point %s in %s (disk copy, create, until running)",
			m.GetId(), on, id, took.Round(time.Millisecond))
	} else {
		if id, _, err = r.meta.GetDeploymentPluginMetadata(ctx, metaRestored); err != nil {
			return fmt.Errorf("read restored point: %w", err)
		}
		if err := r.waitPhase(ctx, m.GetId(), vxmachinepb.Phase_PHASE_RUNNING); err != nil {
			return err
		}
		on = r.where(ctx, m.GetId())
	}
	routeStart := time.Now()
	if _, err := r.route(ctx, portMain, m.GetId()); err != nil {
		return err
	}
	r.log.Infof("Routed the main port to it in %s", time.Since(routeStart).Round(time.Millisecond))
	r.log.Successf("Restored point %s (version %s) as %s%s and routed the main port to it in %s",
		id, version, m.GetId(), on, time.Since(start).Round(time.Millisecond))
	return r.takeOver(ctx, m.GetId(), old)
}

// restorePoint is the newest kept rollback point of version from an earlier
// deployment.
func (r *run) restorePoint(ctx context.Context, version string) (*vxmachinepb.Point, error) {
	ps, err := r.rollbackPoints(ctx)
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, p := range ps {
		l := p.GetLabels()
		if l[labelDeployment] == r.deployment {
			continue
		}
		if l[labelVersion] == version {
			return r.waitPoint(ctx, p.GetId())
		}
		v := l[labelVersion]
		if v == "" {
			v = "unlabelled"
		}
		kept = append(kept, fmt.Sprintf("%s (%s)", v, p.GetId()))
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("no rollback point of version %q is kept, and none of any other version", version)
	}
	return nil, fmt.Errorf("no rollback point of version %q is kept; kept, newest first: %s", version, strings.Join(kept, ", "))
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
		if v := pt.GetLabels()[labelVersion]; v != "" {
			labels[labelVersion] = v
		}
		restored, err := r.findMachine(ctx, labels)
		if err != nil {
			return err
		}
		if restored == nil {
			network, err := r.appNetwork(ctx)
			if err != nil {
				return err
			}
			forkStart := time.Now()
			if restored, err = r.fork(ctx, pt, network, nil, r.spec.Name+"-restore-"+r.short(), labels); err != nil {
				return err
			}
			took := time.Since(forkStart)
			r.log.Infof("Started %s%s from point %s in %s (disk copy, create, until running)",
				restored.GetId(), r.where(ctx, restored.GetId()), id, took.Round(time.Millisecond))
		}
		routeStart := time.Now()
		if _, err := r.route(ctx, portMain, restored.GetId()); err != nil {
			return err
		}
		r.log.Infof("Routed the main port to it in %s", time.Since(routeStart).Round(time.Millisecond))
		if err := r.meta.PutDeploymentPluginMetadata(ctx, metaLive, restored.GetId()); err != nil {
			return fmt.Errorf("record live machine: %w", err)
		}
		took := time.Since(start)
		r.log.Successf("Restored point %s as %s%s and routed the main port to it in %s",
			id, restored.GetId(), r.where(ctx, restored.GetId()), took.Round(time.Millisecond))
	} else {
		r.log.Infof("The main port still routes to %q%s: the new version never served it", live, r.where(ctx, live))
	}
	if err := r.releasePort(ctx, portCanary); err != nil {
		return err
	}
	if cand != nil {
		on := r.where(ctx, cand.GetId())
		if err := r.removeMachine(ctx, cand.GetId()); err != nil {
			return err
		}
		r.log.Infof("Removed the new machine %s%s", cand.GetId(), on)
	}
	return nil
}
