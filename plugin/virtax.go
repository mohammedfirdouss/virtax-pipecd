package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	sdk "github.com/pipe-cd/piped-plugin-sdk-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mohammedfirdouss/virtax-pipecd/virtax"
	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	insidepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/inside"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	networkpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/network"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	portpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/port"
	rangepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/range"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// Labels the plugin puts on what it makes in virtax.
const (
	labelApp        = "pipecd-app"
	labelDeployment = "pipecd-deployment"
	labelPurpose    = "pipecd-purpose" // release, rehearse, restore
	labelPort       = "pipecd-port"    // main, canary
	// labelVersion is the image tag a release machine runs, and the tag of the
	// machine a rollback point was captured from.
	labelVersion = "pipecd-version"

	purposeRelease  = "release"
	purposeRehearse = "rehearse"
	purposeRestore  = "restore"
	purposeRollback = "rollback"

	portMain   = "main"
	portCanary = "canary"

	// netName is the net device every machine of the app has, and ports route to.
	netName = "eth0"
	// dataDisk is the block device the app's data disk is plugged in as.
	dataDisk = "data"

	metaPoint     = "virtax-point"
	metaCandidate = "virtax-candidate"
	metaLive      = "virtax-live"
	metaRestored  = "virtax-restored-point"
)

// Tunables, shortened by the tests.
var (
	pollInterval = 200 * time.Millisecond
	readyTimeout = 5 * time.Minute
)

type metaStore interface {
	GetDeploymentPluginMetadata(ctx context.Context, key string) (string, bool, error)
	PutDeploymentPluginMetadata(ctx context.Context, key, value string) error
}

// run is everything one stage execution needs.
type run struct {
	vx         *virtax.Client
	spec       *AppSpec
	target     *DeployTargetConfig
	deployment string
	meta       metaStore
	log        sdk.StageLogPersister

	// runningImage is the image in the running deployment's config, if any.
	// It names the live version when the live machine has no version label.
	runningImage string
}

func (r *run) short() string {
	if len(r.deployment) > 8 {
		return r.deployment[:8]
	}
	return r.deployment
}

func (r *run) labels(extra ...string) map[string]string {
	l := map[string]string{labelApp: r.spec.Name}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func (r *run) deploymentLabels(purpose string) map[string]string {
	return r.labels(labelDeployment, r.deployment, labelPurpose, purpose)
}

func described(name string, labels map[string]string) *vxmachinepb.Described {
	return &vxmachinepb.Described{Name: proto.String(name), Labels: &vxmachinepb.Labels{Labels: labels}}
}

func notFound(err error) bool { return status.Code(err) == codes.NotFound }

// cleanupCtx outlives a cancelled stage so that what it made is still removed.
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// --- ports and the live machine ---

func (r *run) findPort(ctx context.Context, role string) (*vxclusterpb.PublicPort, error) {
	a, err := r.vx.Port.List(ctx, &portpb.ListRequest{Matching: &vxmachinepb.Matching{Labels: r.labels(labelPort, role)}})
	if err != nil {
		return nil, fmt.Errorf("list %s port: %w", role, err)
	}
	if len(a.GetPorts()) == 0 {
		return nil, nil
	}
	return a.GetPorts()[0], nil
}

// live is the machine the main port routes to: the one users reach. Keeping
// this fact only in virtax means it cannot drift from what serves traffic.
func (r *run) live(ctx context.Context) (string, error) {
	p, err := r.findPort(ctx, portMain)
	if err != nil || p == nil {
		return "", err
	}
	id := p.GetTo().GetMachine()
	if id == "" {
		return "", nil
	}
	if _, err := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: id}); err != nil {
		if notFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get live machine %s: %w", id, err)
	}
	return id, nil
}

// route points the app's port of this role at machine, allocating it the first time.
func (r *run) route(ctx context.Context, role, machine string) (*vxclusterpb.PublicPort, error) {
	to := &vxclusterpb.Target{Machine: machine, Net: netName, Port: r.spec.Port}
	p, err := r.findPort(ctx, role)
	if err != nil {
		return nil, err
	}
	if p != nil {
		if p.GetTo().GetMachine() == machine && p.GetTo().GetPort() == r.spec.Port {
			return p, nil
		}
		p, err = r.vx.Port.Point(ctx, &portpb.PointRequest{Port: p.GetId(), To: to})
		if err != nil {
			return nil, fmt.Errorf("route %s port: %w", role, err)
		}
		return p, nil
	}
	rng, err := r.portRange(ctx)
	if err != nil {
		return nil, err
	}
	p, err = r.vx.Port.Allocate(ctx, &portpb.AllocateRequest{
		Range:     rng,
		Protocol:  vxclusterpb.Protocol_PROTOCOL_TCP,
		To:        to,
		Described: described(r.spec.Name+"-"+role, r.labels(labelPort, role)),
	})
	if err != nil {
		return nil, fmt.Errorf("allocate %s port on range %s: %w", role, rng, err)
	}
	r.log.Infof("Allocated the %s port %s:%d", role, p.GetAddress(), p.GetPort())
	return p, nil
}

func (r *run) portRange(ctx context.Context) (string, error) {
	if r.target.PortRange != "" {
		return r.target.PortRange, nil
	}
	a, err := r.vx.Range.List(ctx, &rangepb.ListRequest{})
	if err != nil {
		return "", fmt.Errorf("list ranges: %w", err)
	}
	for _, rg := range a.GetRanges() {
		if rg.GetUse() == vxclusterpb.RangeUse_RANGE_USE_PORTS {
			return rg.GetName(), nil
		}
	}
	return "", errors.New("the cluster has no range for ports; set portRange")
}

// --- networks ---

func (r *run) appNetwork(ctx context.Context) (string, error) {
	n := r.target.Network
	if n == "" {
		return "", errors.New("deploy target: network is required")
	}
	if strings.HasPrefix(n, "net_") {
		return n, nil
	}
	return r.ensureNetwork(ctx, n, r.labels())
}

func (r *run) ensureNetwork(ctx context.Context, name string, labels map[string]string) (string, error) {
	a, err := r.vx.Network.List(ctx, &networkpb.ListRequest{Matching: &vxmachinepb.Matching{Name: proto.String(name)}})
	if err != nil {
		return "", fmt.Errorf("list networks: %w", err)
	}
	if len(a.GetNetworks()) > 0 {
		return a.GetNetworks()[0].GetId(), nil
	}
	n, err := r.vx.Network.Create(ctx, &networkpb.CreateRequest{Described: described(name, labels)})
	if err != nil {
		return "", fmt.Errorf("create network %s: %w", name, err)
	}
	return n.GetId(), nil
}

// --- machines ---

func (r *run) findMachine(ctx context.Context, labels map[string]string) (*vxclusterpb.Placed, error) {
	a, err := r.vx.Machine.List(ctx, &machinepb.ListRequest{Matching: &vxmachinepb.Matching{Labels: labels}})
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	if len(a.GetMachines()) == 0 {
		return nil, nil
	}
	return a.GetMachines()[0], nil
}

// candidate is this deployment's new-version machine, made from the image the
// first time it is asked for.
func (r *run) candidate(ctx context.Context) (*vxclusterpb.Placed, error) {
	labels := r.deploymentLabels(purposeRelease)
	labels[labelVersion] = imageTag(r.spec.Image)
	m, err := r.findMachine(ctx, labels)
	if err != nil {
		return nil, err
	}
	if m == nil {
		net, err := r.appNetwork(ctx)
		if err != nil {
			return nil, err
		}
		name := r.spec.Name + "-" + r.short()
		devices := []*vxmachinepb.Device{netDevice(net, nil)}
		if r.spec.Data != nil {
			data, err := r.releaseData(ctx, name, labels)
			if err != nil {
				return nil, err
			}
			devices = append(devices, data...)
		}
		if m, err = r.createFromImage(ctx, name, labels, &vxmachinepb.Run{Args: r.spec.Args}, devices); err != nil {
			return nil, err
		}
		r.log.Infof("Created %s (%s) from %s", name, m.GetId(), r.spec.Image)
	}
	if err := r.meta.PutDeploymentPluginMetadata(ctx, metaCandidate, m.GetId()); err != nil {
		return nil, fmt.Errorf("record candidate: %w", err)
	}
	return m, r.waitPhase(ctx, m.GetId(), vxmachinepb.Phase_PHASE_RUNNING)
}

// createFromImage makes a machine that boots from a disk of the new
// version's image and runs inside it, with devices.
func (r *run) createFromImage(ctx context.Context, name string, labels map[string]string, inside *vxmachinepb.Run, devices []*vxmachinepb.Device) (*vxclusterpb.Placed, error) {
	d, err := r.imageDisk(ctx, name+"-boot", labels)
	if err != nil {
		return nil, err
	}
	m, err := r.createMachine(ctx, name, &machinepb.CreateRequest{
		Start: &vxmachinepb.Start{From: &vxmachinepb.Start_Oci{Oci: &vxmachinepb.FromOci{
			Disk:   d,
			Size:   &vxmachinepb.Size{Cpus: r.spec.cpus(), Memory: r.spec.memoryBytes()},
			Inside: &vxmachinepb.Inside{Run: inside},
		}}},
		Described: described(name, labels),
		Devices:   devices,
	})
	if err != nil {
		return nil, fmt.Errorf("create machine %s: %w", name, err)
	}
	return m, nil
}

// createMachine creates a machine once no worker still holds its disks.
func (r *run) createMachine(ctx context.Context, name string, req *machinepb.CreateRequest) (m *vxclusterpb.Placed, err error) {
	err = r.retryHeld(ctx, "create "+name, func() error {
		m, err = r.vx.Machine.Create(ctx, req)
		return err
	})
	return m, err
}

// releaseData is the data disk of a new release machine: a copy of the live
// machine's data disk, or an empty disk when nothing is live yet.
func (r *run) releaseData(ctx context.Context, name string, labels map[string]string) ([]*vxmachinepb.Device, error) {
	live, err := r.live(ctx)
	if err != nil {
		return nil, err
	}
	if live == "" {
		d, err := r.vx.Disk.Create(ctx, &diskpb.CreateRequest{Size: r.spec.Data.sizeBytes(), Described: described(name+"-"+dataDisk, labels)})
		if err != nil {
			return nil, fmt.Errorf("create the data disk: %w", err)
		}
		if err := r.waitDisk(ctx, d.GetId()); err != nil {
			return nil, err
		}
		r.log.Infof("Nothing is live yet: made an empty data disk %s for %s", d.GetId(), r.spec.Data.MountAt)
		return []*vxmachinepb.Device{dataDevice(dataDisk, d.GetId(), r.spec.Data.MountAt)}, nil
	}
	pt, err := r.capture(ctx, live, name+"-data", labels)
	if err != nil {
		return nil, err
	}
	defer func() {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		if _, err := r.vx.Point.Remove(cctx, &pointpb.RemoveRequest{Point: pt.GetId()}); err != nil && !notFound(err) {
			r.log.Errorf("Removing point %s: %v", pt.GetId(), err)
		}
	}()
	devices, err := r.copyData(ctx, pt, name, labels)
	if err != nil {
		return nil, err
	}
	r.log.Infof("Copied the data disk of the live machine %s (point %s)", live, pt.GetId())
	return devices, nil
}

// copyData copies every disk of the point but the boot disk, and gives them
// back as block devices mounted where they were. The app's data disk must be
// among them.
func (r *run) copyData(ctx context.Context, pt *vxmachinepb.Point, name string, labels map[string]string) ([]*vxmachinepb.Device, error) {
	frozen := map[string]string{}
	for _, d := range pt.GetDisks() {
		frozen[d.GetName()] = d.GetDisk()
	}
	var devices []*vxmachinepb.Device
	for _, dev := range pt.GetShape().GetDevices() {
		b := dev.GetBlock()
		if b == nil || b.GetName() == "boot" {
			continue
		}
		src, ok := frozen[b.GetName()]
		if !ok {
			return nil, fmt.Errorf("point %s has no disk for device %s", pt.GetId(), b.GetName())
		}
		c, err := r.copyDisk(ctx, src, described(name+"-"+b.GetName(), labels))
		if err != nil {
			return nil, fmt.Errorf("copy disk %s of point %s: %w", b.GetName(), pt.GetId(), err)
		}
		if err := r.waitDisk(ctx, c.GetId()); err != nil {
			return nil, err
		}
		mount := b.GetMountAt()
		if b.GetName() == dataDisk {
			mount = r.spec.Data.MountAt
		}
		devices = append(devices, dataDevice(b.GetName(), c.GetId(), mount))
	}
	for _, d := range devices {
		if d.GetBlock().GetName() == dataDisk {
			return devices, nil
		}
	}
	return nil, fmt.Errorf("the live machine %s has no %q disk to copy (made before data disks?)", pt.GetOf(), dataDisk)
}

func dataDevice(name, disk, mountAt string) *vxmachinepb.Device {
	b := &vxmachinepb.BlockDevice{Name: name, Disk: disk}
	if mountAt != "" {
		b.MountAt = &mountAt
	}
	return &vxmachinepb.Device{Kind: &vxmachinepb.Device_Block{Block: b}}
}

// imageDisk makes a disk from the new version's image and waits until it is ready.
func (r *run) imageDisk(ctx context.Context, name string, labels map[string]string) (string, error) {
	req := &diskpb.FromImageRequest{Image: r.spec.Image, Described: described(name, labels)}
	if c := r.target.RegistryCredential; c != "" {
		req.Credential = &c
	}
	d, err := r.vx.Disk.FromImage(ctx, req)
	if err != nil {
		return "", fmt.Errorf("disk from image %s: %w", r.spec.Image, err)
	}
	return d.GetId(), r.waitDisk(ctx, d.GetId())
}

func netDevice(network string, egress *vxmachinepb.Egress) *vxmachinepb.Device {
	return &vxmachinepb.Device{Kind: &vxmachinepb.Device_Net{Net: &vxmachinepb.NetDevice{Name: netName, Network: network, Egress: egress}}}
}

// noEgress lets nothing out of a net device, IPv4 or IPv6: what
// `vx machine create --egress eth0=none` sends.
func noEgress() *vxmachinepb.Egress {
	return &vxmachinepb.Egress{Egress: &vxmachinepb.Egress_Everything{Everything: false}}
}

// waitPhase polls Machine/Get until the machine is in phase. When it gives up,
// the error says what virtax last said the machine waits for.
func (r *run) waitPhase(ctx context.Context, id string, phase vxmachinepb.Phase) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	waiting := ""
	for {
		m, err := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: id})
		if err != nil {
			return fmt.Errorf("wait for %s%s: %w", id, waiting, err)
		}
		if m.GetPhase() == phase {
			return nil
		}
		waiting = ""
		if w := m.GetWaiting(); w != "" {
			waiting = fmt.Sprintf(" (waiting for: %s)", w)
		}
		if off := m.GetCalledOff(); off != nil && m.GetWanted() == phase {
			return fmt.Errorf("machine %s: called off: %s", id, off.GetWhy())
		}
		if m.GetWanted() != phase {
			return fmt.Errorf("machine %s now wants %s, not %s", id, m.GetWanted(), phase)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("machine %s did not reach %s%s: %w", id, phase, waiting, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// removeMachine stops and removes a machine and the disks it leaves. A machine
// that is already gone counts as removed.
func (r *run) removeMachine(ctx context.Context, id string) error {
	left, err := r.removeMachineOnly(ctx, id)
	if err != nil {
		return err
	}
	return r.removeDisks(ctx, left)
}

// removeMachineOnly stops and removes a machine and returns the disks it leaves.
func (r *run) removeMachineOnly(ctx context.Context, id string) ([]string, error) {
	if _, err := r.vx.Machine.Stop(ctx, &machinepb.StopRequest{Machine: id}); err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stop %s: %w", id, err)
	}
	if err := r.waitPhase(ctx, id, vxmachinepb.Phase_PHASE_STOPPED); err != nil {
		return nil, err
	}
	a, err := r.vx.Machine.Remove(ctx, &machinepb.RemoveRequest{Machine: id})
	if err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("remove %s: %w", id, err)
	}
	return a.GetLeft(), nil
}

// --- disks and points ---

// copyDisk copies a disk once no worker still holds it.
func (r *run) copyDisk(ctx context.Context, disk string, d *vxmachinepb.Described) (c *vxmachinepb.Disk, err error) {
	err = r.retryHeld(ctx, "copy disk "+disk, func() error {
		c, err = r.vx.Disk.Copy(ctx, &diskpb.CopyRequest{Disk: disk, Described: d})
		return err
	})
	return c, err
}

// removeDisks removes disks, waiting for those a worker still holds. They
// share one time limit, and a held disk does not keep the others waiting.
func (r *run) removeDisks(ctx context.Context, disks []string) error {
	held, err := r.tryRemoveDisks(ctx, disks)
	return errors.Join(err, r.removeHeldDisks(ctx, held))
}

// removeHeldDisks removes disks that a worker held when they were last tried.
// When it gives up, the error names every disk still held.
func (r *run) removeHeldDisks(ctx context.Context, held []string) error {
	if len(held) == 0 {
		return nil
	}
	var errs []error
	err := r.retryHeld(ctx, "remove disk "+strings.Join(held, ", "), func() error {
		var refused []error
		var still []string
		for _, d := range held {
			switch err := r.removeDisk(ctx, d); {
			case notLetGo(err) != nil:
				still, refused = append(still, d), append(refused, err)
			case err != nil:
				errs = append(errs, err)
			}
		}
		held = still
		return errors.Join(refused...)
	})
	return errors.Join(append(errs, err)...)
}

// tryRemoveDisks asks once for each disk to be removed, and returns those that
// a worker still holds.
func (r *run) tryRemoveDisks(ctx context.Context, disks []string) (held []string, err error) {
	var errs []error
	for _, d := range disks {
		if err := r.removeDisk(ctx, d); notLetGo(err) != nil {
			held = append(held, d)
		} else {
			errs = append(errs, err)
		}
	}
	return held, errors.Join(errs...)
}

// removeDisk asks once for a disk to be removed. One that is already gone
// counts as removed.
func (r *run) removeDisk(ctx context.Context, disk string) error {
	if _, err := r.vx.Disk.Remove(ctx, &diskpb.RemoveRequest{Disk: disk}); err != nil && !notFound(err) {
		return fmt.Errorf("remove disk %s: %w", disk, err)
	}
	return nil
}

func (r *run) waitDisk(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	d, err := r.vx.Disk.Ready(ctx, &diskpb.ReadyRequest{Disk: id})
	if err != nil {
		return fmt.Errorf("wait for disk %s: %w", id, err)
	}
	if d.Failed != nil {
		return fmt.Errorf("disk %s failed: %s", id, d.GetFailed())
	}
	return nil
}

func (r *run) capture(ctx context.Context, machine, name string, labels map[string]string) (*vxmachinepb.Point, error) {
	// A point's disks hold only what the guest has written out; writes still in
	// its page cache are in the point's memory. Copies of the data disk are used
	// without that memory, so the guest flushes first.
	if res, err := r.exec(ctx, machine, []string{"sync"}); err != nil || !res.ok() {
		r.log.Infof("Could not flush %s before capturing it (%v %s); recent writes may be missing from copies of its disks", machine, err, res)
	}
	var p *vxmachinepb.Point
	err := r.retryHeld(ctx, "capture "+machine, func() (err error) {
		p, err = r.vx.Machine.Capture(ctx, &machinepb.CaptureRequest{Machine: machine, Described: described(name, labels)})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("capture %s: %w", machine, err)
	}
	return r.waitPoint(ctx, p.GetId())
}

func (r *run) waitPoint(ctx context.Context, id string) (*vxmachinepb.Point, error) {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	p, err := r.vx.Point.Ready(ctx, &pointpb.ReadyRequest{Point: id})
	if err != nil {
		return nil, fmt.Errorf("wait for point %s: %w", id, err)
	}
	if p.Failed != nil {
		return nil, fmt.Errorf("point %s can never be ready: %s", id, p.GetFailed())
	}
	return p, nil
}

// fork starts a machine from a ready point, per build/fork.md: copy every
// disk of the point, then create the machine from the point with the copies
// as devices of the same names. Every net device joins network with egress.
func (r *run) fork(ctx context.Context, pt *vxmachinepb.Point, network string, egress *vxmachinepb.Egress, name string, labels map[string]string) (*vxclusterpb.Placed, error) {
	copies := map[string]string{}
	for _, d := range pt.GetDisks() {
		c, err := r.copyDisk(ctx, d.GetDisk(), described(name+"-"+d.GetName(), labels))
		if err != nil {
			return nil, fmt.Errorf("copy disk %s of point %s: %w", d.GetName(), pt.GetId(), err)
		}
		if err := r.waitDisk(ctx, c.GetId()); err != nil {
			return nil, err
		}
		copies[d.GetName()] = c.GetId()
	}
	boot, ok := copies["boot"]
	if !ok {
		return nil, fmt.Errorf("point %s has no boot disk", pt.GetId())
	}
	var devices []*vxmachinepb.Device
	for _, dev := range pt.GetShape().GetDevices() {
		switch k := dev.GetKind().(type) {
		case *vxmachinepb.Device_Net:
			devices = append(devices, &vxmachinepb.Device{Kind: &vxmachinepb.Device_Net{Net: &vxmachinepb.NetDevice{
				Name: k.Net.GetName(), Network: network, Egress: egress,
			}}})
		case *vxmachinepb.Device_Block:
			if k.Block.GetName() == "boot" {
				continue
			}
			devices = append(devices, &vxmachinepb.Device{Kind: &vxmachinepb.Device_Block{Block: &vxmachinepb.BlockDevice{
				Name: k.Block.GetName(), Disk: copies[k.Block.GetName()], MountAt: k.Block.MountAt,
			}}})
		}
	}
	m, err := r.createMachine(ctx, name, &machinepb.CreateRequest{
		Start:     &vxmachinepb.Start{From: &vxmachinepb.Start_Point{Point: &vxmachinepb.FromPoint{Point: pt.GetId(), Disk: boot}}},
		Described: described(name, labels),
		Devices:   devices,
	})
	if err != nil {
		return nil, fmt.Errorf("create %s from point %s: %w", name, pt.GetId(), err)
	}
	return m, r.waitPhase(ctx, m.GetId(), vxmachinepb.Phase_PHASE_RUNNING)
}

// --- inside ---

// waitListening waits until something in the machine listens on the app's
// port. A running machine's app may still be starting: a check made then would
// fail a good version, and a public port routed then would drop connections.
func (r *run) waitListening(ctx context.Context, machine string) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for {
		err := r.dial(ctx, machine)
		if err == nil {
			return nil
		}
		if !notFound(err) {
			return err
		}
		m, gerr := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: machine})
		if gerr != nil {
			return fmt.Errorf("wait for %s to listen: %w", machine, gerr)
		}
		if m.GetPhase() != vxmachinepb.Phase_PHASE_RUNNING {
			return fmt.Errorf("machine %s stopped (%s) before it listened on port %d", machine, m.GetPhase(), r.spec.Port)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("nothing listens on port %d in %s: %w", r.spec.Port, machine, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// dialTimeout is how long dial waits for a refusal, which comes at once.
var dialTimeout = 2 * time.Second

// endsFirst reports whether ctx's own deadline is the one dctx, made from it, ends at.
func endsFirst(ctx, dctx context.Context) bool {
	outer, ok := ctx.Deadline()
	inner, _ := dctx.Deadline()
	return ok && !inner.Before(outer)
}

// dial opens a tunnel to the app's port and sends nothing, so the app counts
// no request. The error is NotFound when nothing listens there.
func (r *run) dial(ctx context.Context, machine string) error {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	s, err := r.vx.Inside.Tunnel(dctx)
	if err == nil {
		err = s.Send(&insidepb.TunnelRequest{Request: &insidepb.TunnelRequest_Start{Start: &insidepb.TunnelStart{
			Machine: machine, To: &insidepb.TunnelStart_Port{Port: &insidepb.Port{Port: r.spec.Port}},
		}}})
	}
	if err == nil {
		_ = s.CloseSend()
		_, err = s.Recv()
	}
	// An app that keeps a silent connection open has accepted it. When ctx ends
	// before dialTimeout, running out of time says nothing about the app.
	silent := status.Code(err) == codes.DeadlineExceeded && ctx.Err() == nil && !endsFirst(ctx, dctx)
	if err == nil || errors.Is(err, io.EOF) || silent {
		return nil
	}
	return fmt.Errorf("tunnel to %s:%d: %w", machine, r.spec.Port, err)
}

// httpGet asks the app for path on its port over Inside/Tunnel, the
// machine's own channel through the control API. It needs no route from
// piped to the machine or its public ports, only the API piped already uses.
func (r *run) httpGet(ctx context.Context, machine, path string) (*http.Response, error) {
	return r.httpRequest(ctx, machine, http.MethodGet, path)
}

// httpRequest sends one request with method and no body, like httpGet.
func (r *run) httpRequest(ctx context.Context, machine, method, path string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s, err := r.vx.Inside.Tunnel(ctx)
	if err != nil {
		return nil, fmt.Errorf("tunnel to %s: %w", machine, err)
	}
	req := fmt.Sprintf("%s %s HTTP/1.0\r\nHost: localhost\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", method, path)
	if err := s.Send(&insidepb.TunnelRequest{Request: &insidepb.TunnelRequest_Start{Start: &insidepb.TunnelStart{
		Machine: machine, To: &insidepb.TunnelStart_Port{Port: &insidepb.Port{Port: r.spec.Port}},
	}}}); err != nil {
		return nil, fmt.Errorf("tunnel to %s: %w", machine, err)
	}
	if err := s.Send(&insidepb.TunnelRequest{Request: &insidepb.TunnelRequest_Chunk{Chunk: &insidepb.Chunk{Bytes: []byte(req)}}}); err != nil {
		return nil, fmt.Errorf("tunnel to %s: %w", machine, err)
	}
	var b bytes.Buffer
	for {
		c, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tunnel to %s:%d: %w", machine, r.spec.Port, err)
		}
		b.Write(c.GetBytes())
	}
	_ = s.CloseSend()
	resp, err := http.ReadResponse(bufio.NewReader(&b), &http.Request{Method: method})
	if err != nil {
		return nil, fmt.Errorf("%s %s on %s:%d: %w", method, path, machine, r.spec.Port, err)
	}
	return resp, nil
}

// readFile reads a file inside the machine with cat, over Inside/Exec.
// Fs/Read does not serve /proc, so the image needs a cat.
func (r *run) readFile(ctx context.Context, machine, path string) (string, error) {
	res, err := r.exec(ctx, machine, []string{"cat", path})
	if err != nil {
		return "", err
	}
	if !res.ok() {
		return "", fmt.Errorf("cat %s in %s: %s: %s", path, machine, res, strings.TrimSpace(res.output))
	}
	return res.output, nil
}

type execResult struct {
	code   int32
	signal string
	output string
}

func (e execResult) ok() bool { return e.signal == "" && e.code == 0 }

func (e execResult) String() string {
	if e.signal != "" {
		return "killed by " + e.signal
	}
	return fmt.Sprintf("exit code %d", e.code)
}

// exec runs command in the machine over Inside/Exec and collects what it writes.
func (r *run) exec(ctx context.Context, machine string, command []string) (execResult, error) {
	s, err := r.vx.Inside.Exec(ctx)
	if err != nil {
		return execResult{}, fmt.Errorf("exec in %s: %w", machine, err)
	}
	start := &insidepb.ExecRequest{Request: &insidepb.ExecRequest_Start{Start: &insidepb.ExecStart{
		Machine: machine, Exec: &insidepb.Exec{Command: command},
	}}}
	eof := &insidepb.ExecRequest{Request: &insidepb.ExecRequest_Typed{Typed: &insidepb.Typed{Typed: &insidepb.Typed_End{End: true}}}}
	if err := s.Send(start); err != nil {
		return execResult{}, fmt.Errorf("exec in %s: %w", machine, err)
	}
	// EOF here means the call has already ended, as when the command finished at
	// once: Recv has what it wrote and how it ended.
	if err := s.Send(eof); err != nil && !errors.Is(err, io.EOF) {
		return execResult{}, fmt.Errorf("exec in %s: %w", machine, err)
	}
	var out strings.Builder
	for {
		w, err := s.Recv()
		if err != nil {
			return execResult{output: out.String()}, fmt.Errorf("exec in %s: %w", machine, err)
		}
		switch k := w.GetWritten().(type) {
		case *insidepb.Written_Output:
			out.Write(k.Output)
		case *insidepb.Written_Errors:
			out.Write(k.Errors)
		case *insidepb.Written_Exited:
			_ = s.CloseSend()
			return execResult{code: k.Exited.GetCode(), signal: k.Exited.GetSignal(), output: out.String()}, nil
		}
	}
}
