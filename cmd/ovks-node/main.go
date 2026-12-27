// Command ovks-node runs in the VMs of a cluster: it gets the configuration of its node from
// ovks-server, runs kubeadm and reports the result. For now it only reports its version.
package main

import (
	"fmt"
	"os"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version.String("ovks-node"))
		return
	}
	fmt.Fprintln(os.Stderr, "usage: ovks-node version (joining a cluster is not implemented yet)")
	os.Exit(2)
}
