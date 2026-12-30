// Package virtax dials a virtax cluster's gRPC control API and hands out the
// generated service clients. It adds nothing over the RPCs themselves.
package virtax

//go:generate ./gen.sh

import (
	"context"
	"crypto/tls"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	clusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/cluster"
	diskpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/disk"
	fspb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/fs"
	insidepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/inside"
	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	networkpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/network"
	pointpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/point"
	portpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/port"
	rangepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/range"
)

// Client holds one connection and the service clients built on it.
type Client struct {
	conn    *grpc.ClientConn
	Machine machinepb.MachineClient
	Disk    diskpb.DiskClient
	Point   pointpb.PointClient
	Network networkpb.NetworkClient
	Port    portpb.PortClient
	Range   rangepb.RangeClient
	Inside  insidepb.InsideClient
	Fs      fspb.FsClient
	Cluster clusterpb.ClusterClient
}

type options struct {
	plaintext bool
	tls       *tls.Config
	dial      []grpc.DialOption
}

// Option changes how Dial connects.
type Option func(*options)

// Plaintext connects without TLS, as to a control node at port 7400 inside
// the cluster's private network.
func Plaintext() Option { return func(o *options) { o.plaintext = true } }

// WithTLS sets the TLS config, such as one trusting the cluster's own CA.
// Without it, TLS uses the system roots.
func WithTLS(c *tls.Config) Option { return func(o *options) { o.tls = c } }

// WithDialOptions passes extra options to grpc.NewClient.
func WithDialOptions(d ...grpc.DialOption) Option {
	return func(o *options) { o.dial = append(o.dial, d...) }
}

// Dial connects to addr (host:port). apiKey goes on every call as
// "authorization: Bearer <key>"; an empty key sends no header, which only
// Cluster/Leadership and the sign-in calls accept.
func Dial(ctx context.Context, addr, apiKey string, opts ...Option) (*Client, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	dial := []grpc.DialOption{grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1 << 30))}
	if o.plaintext {
		dial = append(dial, grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		c := o.tls
		if c == nil {
			c = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		dial = append(dial, grpc.WithTransportCredentials(credentials.NewTLS(c)))
	}
	if apiKey != "" {
		dial = append(dial, grpc.WithPerRPCCredentials(bearer{key: apiKey, secure: !o.plaintext}))
	}
	conn, err := grpc.NewClient(addr, append(dial, o.dial...)...)
	if err != nil {
		return nil, fmt.Errorf("dial virtax %s: %w", addr, err)
	}
	return New(conn), nil
}

// New builds a Client on an existing connection.
func New(conn *grpc.ClientConn) *Client {
	return &Client{
		conn:    conn,
		Machine: machinepb.NewMachineClient(conn),
		Disk:    diskpb.NewDiskClient(conn),
		Point:   pointpb.NewPointClient(conn),
		Network: networkpb.NewNetworkClient(conn),
		Port:    portpb.NewPortClient(conn),
		Range:   rangepb.NewRangeClient(conn),
		Inside:  insidepb.NewInsideClient(conn),
		Fs:      fspb.NewFsClient(conn),
		Cluster: clusterpb.NewClusterClient(conn),
	}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

type bearer struct {
	key    string
	secure bool
}

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.key}, nil
}

// RequireTransportSecurity is false only for Plaintext, which the docs give
// for the cluster's private network.
func (b bearer) RequireTransportSecurity() bool { return b.secure }
