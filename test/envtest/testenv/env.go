// Package testenv starts a real kube-apiserver for the envtest suites, installs the CRDs of
// test/envtest/crds and runs the controller the way cmd/controller composes it.
package testenv

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// File names, without extension, in test/envtest/crds.
const (
	DNSEndpointCRD   = "dnsendpoints.externaldns.k8s.io"
	VMCRD            = "virtualmachines.kubevirt.io"
	VMICRD           = "virtualmachineinstances.kubevirt.io"
	VMNetCfgCRD      = "virtualmachinenetworkconfigs.network.harvesterhci.io"
	KubeOVNIPCRD     = "ips.kubeovn.io"
	KubeOVNConfigCRD = "configurations.kubeovn.io"
)

// AllCRDs is every API the controller can read or write.
var AllCRDs = []string{DNSEndpointCRD, VMCRD, VMICRD, VMNetCfgCRD, KubeOVNIPCRD}

// Available reports whether the control-plane binaries are configured. Tests skip without them.
func Available() bool { return os.Getenv("KUBEBUILDER_ASSETS") != "" }

// SkipUnlessAvailable skips the test when there is no control plane.
func SkipUnlessAvailable(t testing.TB) {
	t.Helper()
	if !Available() {
		t.Skip("KUBEBUILDER_ASSETS is not set; run `make test-envtest`")
	}
}

// Env is a running kube-apiserver with etcd.
type Env struct {
	Cfg *rest.Config
	env *envtest.Environment
}

// Start boots a control plane with no CRDs installed.
func Start() (*Env, error) {
	e := &envtest.Environment{}
	cfg, err := e.Start()
	if err != nil {
		return nil, fmt.Errorf("start the control plane: %w", err)
	}
	return &Env{Cfg: cfg, env: e}, nil
}

// StartForTest boots a control plane for one test.
func StartForTest(t testing.TB) *Env {
	t.Helper()
	SkipUnlessAvailable(t)
	e, err := Start()
	require.NoError(t, err)
	t.Cleanup(e.Stop)
	return e
}

func (e *Env) Stop() { _ = e.env.Stop() }

// CRDPath is the file of a CRD, whatever the working directory of the test.
func CRDPath(name string) string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "crds", name+".yaml")
}

// InstallCRDs creates the named CRDs and returns once the apiserver serves them.
func (e *Env) InstallCRDs(names ...string) error {
	var paths []string
	for _, n := range names {
		paths = append(paths, CRDPath(n))
	}
	_, err := envtest.InstallCRDs(e.Cfg, envtest.CRDInstallOptions{Paths: paths, ErrorIfPathMissing: true})
	return err
}

// Kubeconfig writes a cluster-admin kubeconfig and returns its path.
func (e *Env) Kubeconfig(t testing.TB) string {
	t.Helper()
	return e.kubeconfig(t, envtest.User{Name: "vm-dns-test", Groups: []string{"system:masters"}})
}

// DiscoveryOnlyKubeconfig writes the kubeconfig of a user that RBAC lets discover the APIs and nothing more.
func (e *Env) DiscoveryOnlyKubeconfig(t testing.TB) string {
	t.Helper()
	return e.kubeconfig(t, envtest.User{Name: "vm-dns-nobody"})
}

func (e *Env) kubeconfig(t testing.TB, user envtest.User) string {
	t.Helper()
	u, err := e.env.AddUser(user, nil)
	require.NoError(t, err)
	raw, err := u.KubeConfig()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}
