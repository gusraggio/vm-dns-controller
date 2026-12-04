// Package fakecontroller holds the controller doubles of the handler tests.
package fakecontroller

import (
	"sync"
	"time"

	ctlkubevirtv1 "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubevirt.io/v1"
)

type Enqueue struct {
	Namespace, Name string
	After           time.Duration
}

// VirtualMachineController records EnqueueAfter, the only call the handler makes on it.
type VirtualMachineController struct {
	ctlkubevirtv1.VirtualMachineController

	mu    sync.Mutex
	calls []Enqueue
}

func (c *VirtualMachineController) EnqueueAfter(namespace, name string, after time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, Enqueue{namespace, name, after})
}

func (c *VirtualMachineController) Calls() []Enqueue {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Enqueue(nil), c.calls...)
}
