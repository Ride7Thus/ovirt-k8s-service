// Command ovks-node runs in the VMs of a cluster: it gets the configuration of its node from
// ovks-server, runs kubeadm and reports the result.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/node"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
)

func main() {
	command := ""
	if len(os.Args) == 2 {
		command = os.Args[1]
	}
	switch command {
	case "version":
		fmt.Println(version.String("ovks-node"))
	case "join":
		if err := join(); err != nil {
			fmt.Fprintln(os.Stderr, "ovks-node:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: ovks-node join | version")
		os.Exit(2)
	}
}

func join() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger, err := logging.New(os.Stdout, "info")
	if err != nil {
		return err
	}
	logger.WithField("version", version.Version).Info("started")
	return node.New(logger, os.Stdout).Join(ctx)
}
