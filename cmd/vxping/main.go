// vxping prints the leader of a virtax cluster. Cluster/Leadership needs no key.
//
//	vxping -addr 10.0.0.10:7400 -plaintext
//	vxping -addr api.example.com:443
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/mohammedfirdouss/virtax-pipecd/virtax"
	clusterpb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/cluster"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:7400", "control API host:port")
	plaintext := flag.Bool("plaintext", false, "no TLS (inside the cluster network)")
	timeout := flag.Duration("timeout", 10*time.Second, "how long to wait for the leader")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	var opts []virtax.Option
	if *plaintext {
		opts = append(opts, virtax.Plaintext())
	}
	c, err := virtax.Dial(ctx, *addr, os.Getenv("VIRTAX_API_KEY"), opts...)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	stream, err := c.Cluster.Leadership(ctx, &clusterpb.LeadershipRequest{})
	if err != nil {
		log.Fatal(err)
	}
	answer, err := stream.Recv()
	if err != nil {
		log.Fatalf("leadership: %v", err)
	}
	fmt.Printf("leader %s at %s\n", answer.GetLeader().GetName(), answer.GetLeader().GetAt())
}
