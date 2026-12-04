package main

import (
	"os"

	controllergen "github.com/rancher/wrangler/v3/pkg/controller-gen"
	"github.com/rancher/wrangler/v3/pkg/controller-gen/args"
	"github.com/sirupsen/logrus"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func main() {
	if err := os.Unsetenv("GOPATH"); err != nil {
		logrus.Fatalf("failed to unset GOPATH: %v", err)
	}
	controllergen.Run(args.Options{
		OutputPackage: "github.com/gusraggio/vm-dns-controller/pkg/generated",
		Boilerplate:   "scripts/boilerplate.go.txt",
		Groups: map[string]args.Group{
			"externaldns.k8s.io": {
				Types: []interface{}{
					"./pkg/apis/externaldns.k8s.io/v1alpha1",
				},
				GenerateTypes:   true,
				GenerateClients: true,
			},
			"network.harvesterhci.io": {
				Types: []interface{}{
					"./pkg/apis/network.harvesterhci.io/v1alpha1",
				},
				GenerateTypes:   true,
				GenerateClients: true,
			},
			"kubeovn.io": {
				Types: []interface{}{
					"./pkg/apis/kubeovn.io/v1",
				},
				GenerateTypes:   true,
				GenerateClients: true,
			},
			kubevirtv1.SchemeGroupVersion.Group: {
				Types: []interface{}{
					kubevirtv1.VirtualMachine{},
					kubevirtv1.VirtualMachineInstance{},
				},
				GenerateClients: true,
			},
		},
	})
}
