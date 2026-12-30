package virtax

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	vxclusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/cluster"
	clusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/cluster"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
)

type fakeCluster struct {
	clusterpb.UnimplementedClusterServer
	auth chan []string
}

func (f *fakeCluster) Leadership(_ *clusterpb.LeadershipRequest, s grpc.ServerStreamingServer[clusterpb.LeadershipAnswer]) error {
	md, _ := metadata.FromIncomingContext(s.Context())
	f.auth <- md.Get("authorization")
	return s.Send(&clusterpb.LeadershipAnswer{Leader: &vxclusterpb.Control{Name: "control-1", At: "10.0.0.10"}})
}

type fakeMachine struct {
	machinepb.UnimplementedMachineServer
	auth chan []string
}

func (f *fakeMachine) Get(ctx context.Context, r *machinepb.GetRequest) (*vxclusterpb.Placed, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.auth <- md.Get("authorization")
	return &vxclusterpb.Placed{Id: r.GetMachine()}, nil
}

func TestDialPlaintextSendsBearerKey(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	cl := &fakeCluster{auth: make(chan []string, 1)}
	mc := &fakeMachine{auth: make(chan []string, 1)}
	clusterpb.RegisterClusterServer(srv, cl)
	machinepb.RegisterMachineServer(srv, mc)
	go srv.Serve(lis)
	defer srv.Stop()

	ctx := context.Background()
	c, err := Dial(ctx, lis.Addr().String(), "k3y", Plaintext())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	stream, err := c.Cluster.Leadership(ctx, &clusterpb.LeadershipRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if got.GetLeader().GetName() != "control-1" {
		t.Fatalf("leader = %q", got.GetLeader().GetName())
	}
	if a := <-cl.auth; len(a) != 1 || a[0] != "Bearer k3y" {
		t.Fatalf("leadership authorization = %v", a)
	}

	m, err := c.Machine.Get(ctx, &machinepb.GetRequest{Machine: "mch_1"})
	if err != nil {
		t.Fatal(err)
	}
	if m.GetId() != "mch_1" {
		t.Fatalf("id = %q", m.GetId())
	}
	if a := <-mc.auth; len(a) != 1 || a[0] != "Bearer k3y" {
		t.Fatalf("machine authorization = %v", a)
	}
}
