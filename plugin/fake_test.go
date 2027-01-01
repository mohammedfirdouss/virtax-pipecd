package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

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

// cluster is an in-memory virtax control plane: enough of Machine, Disk,
// Point, Network, Port, Range and Inside for the stages, served over gRPC so
// the plugin talks to it through the real generated clients.
type cluster struct {
	mu       sync.Mutex
	n        int
	machines map[string]*vxclusterpb.Placed
	starts   map[string]*vxmachinepb.Start
	disks    map[string]*vxmachinepb.Disk
	// image is the image a disk was made from; copyOf the disk it copies or
	// freezes; size the size an empty disk was made with.
	image    map[string]string
	copyOf   map[string]string
	size     map[string]uint64
	points   map[string]*vxmachinepb.Point
	networks map[string]*vxmachinepb.Network
	ports    map[string]*vxclusterpb.PublicPort
	// portNumber is what every allocated port gets, so a test can serve it.
	portNumber uint32
	// exec answers Inside/Exec with an exit code and output.
	exec func(machine string, command []string) (int32, string)
	// health is the HTTP status the app answers over Inside/Tunnel.
	health int
	// serve, when set, answers Inside/Tunnel instead of health. An error
	// stands for nothing listening on the port.
	serve func(machine, method, path string) (int, string, error)
	// starting is how many more tunnels are refused because the app is not
	// listening yet.
	starting int
	// onRefuse, when set, runs with the lock held on each such refusal.
	onRefuse func(machine string)

	// workers are the cluster's workers, in its order. With none, machines are
	// placed on no named worker and always start.
	workers []string
	// excluded workers take no new machine, as after `vx node exclude`.
	excluded map[string]bool
	// short is why a worker cannot start the machines placed on it yet: they
	// stay stopped, wanted running, and say so as what they wait for.
	short map[string]string
	// pointOn is the worker each point was captured on.
	pointOn map[string]string
	// letGoAfter is how many calls for a disk are refused after its machine
	// stops, before the worker has let the disk go.
	letGoAfter int
	held       map[string]*hold
	// refusals counts the calls refused for each held disk.
	refusals map[string]int
}

// hold is a disk a stopped machine's worker has not let go: left more calls
// for it are refused.
type hold struct {
	worker string
	left   int
}

// stillHeld refuses a call for disk while its former worker has it. It refuses
// whichever worker asks, as virtax does from 0.1.22.
func (c *cluster) stillHeld(disk string) error {
	h := c.held[disk]
	if h == nil {
		return nil
	}
	if h.left == 0 {
		delete(c.held, disk)
		return nil
	}
	h.left--
	c.refusals[disk]++
	st, err := status.New(codes.FailedPrecondition, "a worker has not let the disk go yet").
		WithDetails(&vxmachinepb.DiskNotLetGo{Disk: disk, Worker: h.worker})
	if err != nil {
		return err
	}
	return st.Err()
}

// place picks the worker of a new machine: on when given, or else the one with
// the least memory given, the first of them on a tie. Workers are one size.
func (c *cluster) place(on string) (string, error) {
	if len(c.workers) == 0 {
		return on, nil
	}
	given := map[string]uint64{}
	for _, m := range c.machines {
		if m.Wanted == vxmachinepb.Phase_PHASE_RUNNING {
			given[m.GetOn()] += m.GetShape().GetMemory()
		}
	}
	best := ""
	for _, w := range c.workers {
		if c.excluded[w] || on != "" && w != on {
			continue
		}
		if best == "" || given[w] < given[best] {
			best = w
		}
	}
	if best == "" {
		return "", status.Error(codes.ResourceExhausted, "no worker has room for the machine")
	}
	return best, nil
}

func newCluster(t *testing.T) (*cluster, *virtax.Client) {
	c := &cluster{
		machines: map[string]*vxclusterpb.Placed{},
		starts:   map[string]*vxmachinepb.Start{},
		disks:    map[string]*vxmachinepb.Disk{},
		image:    map[string]string{},
		copyOf:   map[string]string{},
		size:     map[string]uint64{},
		points:   map[string]*vxmachinepb.Point{},
		networks: map[string]*vxmachinepb.Network{},
		ports:    map[string]*vxclusterpb.PublicPort{},
		exec:     func(string, []string) (int32, string) { return 0, "" },
		health:   200,
		excluded: map[string]bool{},
		short:    map[string]string{},
		pointOn:  map[string]string{},
		held:     map[string]*hold{},
		refusals: map[string]int{},
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	machinepb.RegisterMachineServer(srv, machineSrv{cluster: c})
	diskpb.RegisterDiskServer(srv, diskSrv{cluster: c})
	pointpb.RegisterPointServer(srv, pointSrv{cluster: c})
	networkpb.RegisterNetworkServer(srv, networkSrv{cluster: c})
	portpb.RegisterPortServer(srv, portSrv{cluster: c})
	rangepb.RegisterRangeServer(srv, rangeSrv{})
	insidepb.RegisterInsideServer(srv, insideSrv{cluster: c})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return c, virtax.New(conn)
}

func (c *cluster) id(prefix string) string {
	c.n++
	return fmt.Sprintf("%s_%d", prefix, c.n)
}

func matches(m *vxmachinepb.Matching, name string, labels map[string]string) bool {
	if m.Name != nil && m.GetName() != name {
		return false
	}
	for k, v := range m.GetLabels() {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func missing(what, id string) error { return status.Errorf(codes.NotFound, "no such %s %s", what, id) }

func block(name, disk string) *vxmachinepb.Device {
	return &vxmachinepb.Device{Kind: &vxmachinepb.Device_Block{Block: &vxmachinepb.BlockDevice{Name: name, Disk: disk}}}
}

type machineSrv struct {
	machinepb.UnimplementedMachineServer
	*cluster
}

func (c machineSrv) Create(_ context.Context, r *machinepb.CreateRequest) (*vxclusterpb.Placed, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range r.GetDevices() {
		if n := d.GetNet(); n != nil {
			if _, ok := c.networks[n.GetNetwork()]; !ok {
				return nil, missing("network", n.GetNetwork())
			}
		}
	}
	shape := &vxmachinepb.Shape{}
	var boot string
	switch s := r.GetStart().GetFrom().(type) {
	case *vxmachinepb.Start_Oci:
		boot = s.Oci.GetDisk()
		shape.Cpus, shape.Memory = s.Oci.GetSize().GetCpus(), s.Oci.GetSize().GetMemory()
	case *vxmachinepb.Start_Point:
		pt, ok := c.points[s.Point.GetPoint()]
		if !ok {
			return nil, missing("point", s.Point.GetPoint())
		}
		boot = s.Point.GetDisk()
		shape.Cpus, shape.Memory = pt.GetShape().GetCpus(), pt.GetShape().GetMemory()
	}
	if d, ok := c.disks[boot]; !ok || d.Frozen {
		return nil, status.Errorf(codes.FailedPrecondition, "boot disk %s missing or frozen", boot)
	}
	if err := c.stillHeld(boot); err != nil {
		return nil, err
	}
	for _, d := range r.GetDevices() {
		if b := d.GetBlock(); b != nil {
			if disk, ok := c.disks[b.GetDisk()]; !ok || disk.Frozen {
				return nil, status.Errorf(codes.FailedPrecondition, "disk %s of %s missing or frozen", b.GetDisk(), b.GetName())
			}
			if err := c.stillHeld(b.GetDisk()); err != nil {
				return nil, err
			}
		}
	}
	shape.Devices = append([]*vxmachinepb.Device{block("boot", boot)}, r.GetDevices()...)
	on, err := c.place(r.GetOn())
	if err != nil {
		return nil, err
	}
	m := &vxclusterpb.Placed{
		Id: c.id("mch"), Name: r.GetDescribed().GetName(), Labels: r.GetDescribed().GetLabels().GetLabels(),
		Shape: shape, Phase: vxmachinepb.Phase_PHASE_RUNNING, Wanted: vxmachinepb.Phase_PHASE_RUNNING,
	}
	if on != "" {
		m.On = &on
	}
	if why := c.short[on]; why != "" {
		m.Phase, m.Waiting = vxmachinepb.Phase_PHASE_STOPPED, &why
	}
	c.machines[m.Id] = m
	c.starts[m.Id] = r.GetStart()
	return m, nil
}

func (c machineSrv) Get(_ context.Context, r *machinepb.GetRequest) (*vxclusterpb.Placed, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.machines[r.GetMachine()]
	if !ok {
		return nil, missing("machine", r.GetMachine())
	}
	return m, nil
}

func (c machineSrv) List(_ context.Context, r *machinepb.ListRequest) (*machinepb.ListAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &machinepb.ListAnswer{}
	for _, m := range c.machines {
		if matches(r.GetMatching(), m.Name, m.Labels) {
			a.Machines = append(a.Machines, m)
		}
	}
	return a, nil
}

func (c machineSrv) Stop(_ context.Context, r *machinepb.StopRequest) (*vxclusterpb.Wanted, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.machines[r.GetMachine()]
	if !ok {
		return nil, missing("machine", r.GetMachine())
	}
	if m.Phase == vxmachinepb.Phase_PHASE_RUNNING && c.letGoAfter > 0 {
		for _, d := range m.GetShape().GetDevices() {
			if b := d.GetBlock(); b != nil {
				c.held[b.GetDisk()] = &hold{worker: m.GetOn(), left: c.letGoAfter}
			}
		}
	}
	m.Phase, m.Wanted = vxmachinepb.Phase_PHASE_STOPPED, vxmachinepb.Phase_PHASE_STOPPED
	return &vxclusterpb.Wanted{Machine: m.Id, Wanted: m.Wanted}, nil
}

func (c machineSrv) Remove(_ context.Context, r *machinepb.RemoveRequest) (*machinepb.RemoveAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.machines[r.GetMachine()]
	if !ok {
		return nil, missing("machine", r.GetMachine())
	}
	if m.Phase != vxmachinepb.Phase_PHASE_STOPPED {
		return nil, status.Error(codes.FailedPrecondition, "machine is running")
	}
	delete(c.machines, m.Id)
	a := &machinepb.RemoveAnswer{Removed: m.Id}
	for _, d := range m.GetShape().GetDevices() {
		if b := d.GetBlock(); b != nil {
			a.Left = append(a.Left, b.GetDisk())
		}
	}
	return a, nil
}

func (c machineSrv) Capture(_ context.Context, r *machinepb.CaptureRequest) (*vxmachinepb.Point, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.machines[r.GetMachine()]
	if !ok {
		return nil, missing("machine", r.GetMachine())
	}
	for _, d := range m.GetShape().GetDevices() {
		if b := d.GetBlock(); b != nil {
			if err := c.stillHeld(b.GetDisk()); err != nil {
				return nil, err
			}
		}
	}
	pt := &vxmachinepb.Point{
		Id: c.id("pnt"), Of: m.Id, Name: r.GetDescribed().GetName(), Labels: r.GetDescribed().GetLabels().GetLabels(),
		Shape: proto.Clone(m.Shape).(*vxmachinepb.Shape), Ready: true,
		// Each point is made a second after the one before, so order by time is exact.
		Made: timestamppb.New(time.Unix(1_800_000_000+int64(c.n), 0)),
	}
	for _, d := range m.GetShape().GetDevices() {
		if b := d.GetBlock(); b != nil {
			frozen := &vxmachinepb.Disk{Id: c.id("dsk"), Ready: true, Frozen: true}
			c.disks[frozen.Id] = frozen
			c.copyOf[frozen.Id] = b.GetDisk()
			pt.Disks = append(pt.Disks, &vxmachinepb.PointDisk{Name: b.GetName(), Disk: frozen.Id})
		}
	}
	c.points[pt.Id] = pt
	c.pointOn[pt.Id] = m.GetOn()
	return pt, nil
}

type diskSrv struct {
	diskpb.UnimplementedDiskServer
	*cluster
}

func (c diskSrv) newDisk(d *vxmachinepb.Described) *vxmachinepb.Disk {
	disk := &vxmachinepb.Disk{Id: c.id("dsk"), Ready: true, Name: d.GetName(), Labels: d.GetLabels().GetLabels()}
	c.disks[disk.Id] = disk
	return disk
}

func (c diskSrv) Create(_ context.Context, r *diskpb.CreateRequest) (*vxmachinepb.Disk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.newDisk(r.GetDescribed())
	c.size[d.Id] = r.GetSize()
	return d, nil
}

func (c diskSrv) FromImage(_ context.Context, r *diskpb.FromImageRequest) (*vxmachinepb.Disk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.newDisk(r.GetDescribed())
	c.image[d.Id] = r.GetImage()
	return d, nil
}

func (c diskSrv) Copy(_ context.Context, r *diskpb.CopyRequest) (*vxmachinepb.Disk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.disks[r.GetDisk()]; !ok {
		return nil, missing("disk", r.GetDisk())
	}
	if err := c.stillHeld(r.GetDisk()); err != nil {
		return nil, err
	}
	d := c.newDisk(r.GetDescribed())
	c.copyOf[d.Id] = r.GetDisk()
	return d, nil
}

func (c diskSrv) Ready(_ context.Context, r *diskpb.ReadyRequest) (*vxmachinepb.Disk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.disks[r.GetDisk()]
	if !ok {
		return nil, missing("disk", r.GetDisk())
	}
	return d, nil
}

func (c diskSrv) List(_ context.Context, r *diskpb.ListRequest) (*diskpb.ListAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &diskpb.ListAnswer{}
	for _, d := range c.disks {
		if matches(r.GetMatching(), d.Name, d.Labels) {
			a.Disks = append(a.Disks, d)
		}
	}
	return a, nil
}

func (c diskSrv) Remove(_ context.Context, r *diskpb.RemoveRequest) (*diskpb.RemoveAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.disks[r.GetDisk()]; !ok {
		return nil, missing("disk", r.GetDisk())
	}
	for _, m := range c.machines {
		for _, d := range m.GetShape().GetDevices() {
			if d.GetBlock().GetDisk() == r.GetDisk() {
				return nil, status.Errorf(codes.FailedPrecondition, "disk %s in use by %s", r.GetDisk(), m.Id)
			}
		}
	}
	if err := c.stillHeld(r.GetDisk()); err != nil {
		return nil, err
	}
	delete(c.disks, r.GetDisk())
	return &diskpb.RemoveAnswer{Removed: r.GetDisk()}, nil
}

type pointSrv struct {
	pointpb.UnimplementedPointServer
	*cluster
}

func (c pointSrv) Ready(_ context.Context, r *pointpb.ReadyRequest) (*vxmachinepb.Point, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.points[r.GetPoint()]
	if !ok {
		return nil, missing("point", r.GetPoint())
	}
	return p, nil
}

func (c pointSrv) List(_ context.Context, r *pointpb.ListRequest) (*pointpb.ListAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &pointpb.ListAnswer{}
	for _, p := range c.points {
		if matches(r.GetMatching(), p.Name, p.Labels) {
			a.Points = append(a.Points, p)
		}
	}
	return a, nil
}

func (c pointSrv) Remove(_ context.Context, r *pointpb.RemoveRequest) (*pointpb.RemoveAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.points[r.GetPoint()]
	if !ok {
		return nil, missing("point", r.GetPoint())
	}
	for _, d := range p.GetDisks() {
		delete(c.disks, d.GetDisk())
	}
	delete(c.points, p.Id)
	return &pointpb.RemoveAnswer{Removed: p.Id}, nil
}

type networkSrv struct {
	networkpb.UnimplementedNetworkServer
	*cluster
}

func (c networkSrv) Create(_ context.Context, r *networkpb.CreateRequest) (*vxmachinepb.Network, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := &vxmachinepb.Network{Id: c.id("net"), Name: r.GetDescribed().GetName(), Labels: r.GetDescribed().GetLabels().GetLabels()}
	c.networks[n.Id] = n
	return n, nil
}

func (c networkSrv) List(_ context.Context, r *networkpb.ListRequest) (*networkpb.ListAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &networkpb.ListAnswer{}
	for _, n := range c.networks {
		if matches(r.GetMatching(), n.Name, n.Labels) {
			a.Networks = append(a.Networks, n)
		}
	}
	return a, nil
}

func (c networkSrv) Remove(_ context.Context, r *networkpb.RemoveRequest) (*networkpb.RemoveAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.networks[r.GetNetwork()]; !ok {
		return nil, missing("network", r.GetNetwork())
	}
	for _, m := range c.machines {
		for _, d := range m.GetShape().GetDevices() {
			if d.GetNet().GetNetwork() == r.GetNetwork() {
				return nil, status.Errorf(codes.FailedPrecondition, "network in use by %s", m.Id)
			}
		}
	}
	delete(c.networks, r.GetNetwork())
	return &networkpb.RemoveAnswer{Removed: r.GetNetwork()}, nil
}

type portSrv struct {
	portpb.UnimplementedPortServer
	*cluster
}

func (c portSrv) Allocate(_ context.Context, r *portpb.AllocateRequest) (*vxclusterpb.PublicPort, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.GetRange() != "public" {
		return nil, status.Errorf(codes.NotFound, "no such range %s", r.GetRange())
	}
	p := &vxclusterpb.PublicPort{
		Id: c.id("prt"), Range: r.GetRange(), Address: "127.0.0.1", Port: c.portNumber,
		To: r.GetTo(), Name: r.GetDescribed().GetName(), Labels: r.GetDescribed().GetLabels().GetLabels(),
	}
	c.ports[p.Id] = p
	return p, nil
}

func (c portSrv) List(_ context.Context, r *portpb.ListRequest) (*portpb.ListAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := &portpb.ListAnswer{}
	for _, p := range c.ports {
		if matches(r.GetMatching(), p.Name, p.Labels) {
			a.Ports = append(a.Ports, p)
		}
	}
	return a, nil
}

func (c portSrv) Point(_ context.Context, r *portpb.PointRequest) (*vxclusterpb.PublicPort, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.ports[r.GetPort()]
	if !ok {
		return nil, missing("port", r.GetPort())
	}
	if _, ok := c.machines[r.GetTo().GetMachine()]; !ok {
		return nil, missing("machine", r.GetTo().GetMachine())
	}
	p.To = r.GetTo()
	return p, nil
}

func (c portSrv) Release(_ context.Context, r *portpb.ReleaseRequest) (*portpb.ReleaseAnswer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.ports[r.GetPort()]; !ok {
		return nil, missing("port", r.GetPort())
	}
	delete(c.ports, r.GetPort())
	return &portpb.ReleaseAnswer{}, nil
}

type rangeSrv struct {
	rangepb.UnimplementedRangeServer
}

func (rangeSrv) List(context.Context, *rangepb.ListRequest) (*rangepb.ListAnswer, error) {
	return &rangepb.ListAnswer{Ranges: []*vxclusterpb.Range{
		{Name: "hosts", Use: vxclusterpb.RangeUse(1)},
		{Name: "public", Use: vxclusterpb.RangeUse_RANGE_USE_PORTS},
	}}, nil
}

type insideSrv struct {
	insidepb.UnimplementedInsideServer
	*cluster
}

func (c insideSrv) Exec(s grpc.BidiStreamingServer[insidepb.ExecRequest, insidepb.Written]) error {
	first, err := s.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	c.mu.Lock()
	_, ok := c.machines[start.GetMachine()]
	c.mu.Unlock()
	if !ok {
		return missing("machine", start.GetMachine())
	}
	code, out := c.exec(start.GetMachine(), start.GetExec().GetCommand())
	if out != "" {
		if err := s.Send(&insidepb.Written{Written: &insidepb.Written_Output{Output: []byte(out)}}); err != nil {
			return err
		}
	}
	return s.Send(&insidepb.Written{Written: &insidepb.Written_Exited{Exited: &insidepb.Exited{Exited: &insidepb.Exited_Code{Code: code}}}})
}

// Tunnel answers one HTTP request with serve, or else the cluster's health status.
func (c insideSrv) Tunnel(s grpc.BidiStreamingServer[insidepb.TunnelRequest, insidepb.Chunk]) error {
	first, err := s.Recv()
	if err != nil {
		return err
	}
	machine := first.GetStart().GetMachine()
	c.mu.Lock()
	_, ok := c.machines[machine]
	code, serve := c.health, c.serve
	refused := c.starting > 0
	if refused {
		c.starting--
		if ok && c.onRefuse != nil {
			c.onRefuse(machine)
		}
	}
	c.mu.Unlock()
	if !ok {
		return missing("machine", machine)
	}
	if refused {
		return status.Error(codes.NotFound, "nothing listens there inside the machine")
	}
	chunk, err := s.Recv()
	if errors.Is(err, io.EOF) { // the caller only dialled
		return nil
	}
	if err != nil {
		return err
	}
	body := ""
	if serve != nil {
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(chunk.GetChunk().GetBytes())))
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "bad request: %v", err)
		}
		if code, body, err = serve(machine, req.Method, req.URL.RequestURI()); err != nil {
			return status.Error(codes.Unavailable, err.Error())
		}
	}
	resp := fmt.Sprintf("HTTP/1.0 %d %s\r\nContent-Length: %d\r\n\r\n%s", code, http.StatusText(code), len(body), body)
	return s.Send(&insidepb.Chunk{Bytes: []byte(resp)})
}
