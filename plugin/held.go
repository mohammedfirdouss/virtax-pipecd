package main

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/control/machine"
	vxmachinepb "github.com/mohammedfirdouss/virtax-pipecd/virtax/gen/machine"
)

// notLetGo is the disk, and the worker that still holds it, which err was
// refused for; nil when err is anything else.
func notLetGo(err error) *vxmachinepb.DiskNotLetGo {
	s, ok := status.FromError(err)
	if !ok || s.Code() != codes.FailedPrecondition {
		return nil
	}
	for _, d := range s.Details() {
		if held, ok := d.(*vxmachinepb.DiskNotLetGo); ok {
			return held
		}
	}
	return nil
}

// retryHeld calls fn again while virtax refuses it because a worker has not
// let a disk go yet. A worker lets a disk go on its own soon after the disk's
// machine stops or is removed, and a refused call changes nothing. Any other
// error is returned at once, as fn gave it. what names the call in the log.
func (r *run) retryHeld(ctx context.Context, what string, fn func() error) error {
	wait, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	logged := false
	for {
		err := fn()
		held := notLetGo(err)
		if held == nil {
			return err
		}
		if !logged {
			r.log.Infof("Waiting to %s: %s has not let disk %s go yet", what, held.GetWorker(), held.GetDisk())
			logged = true
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("%s still holds disk %s: %w: %w", held.GetWorker(), held.GetDisk(), wait.Err(), err)
		case <-time.After(pollInterval):
		}
	}
}

// where is " on <worker>" for a machine, to end a log line's mention of it,
// or "" when its worker is not known.
func (r *run) where(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	m, err := r.vx.Machine.Get(ctx, &machinepb.GetRequest{Machine: id})
	if err != nil || m.GetOn() == "" {
		return ""
	}
	return " on " + m.GetOn()
}
