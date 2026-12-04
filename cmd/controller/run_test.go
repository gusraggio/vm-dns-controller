package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rancher/wrangler/v3/pkg/signals"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

const (
	waitFor = 30 * time.Second
	tick    = 50 * time.Millisecond
)

// fast shortens the discovery waits, which are seconds and minutes in production.
var fast = timing{gateMin: 20 * time.Millisecond, gateMax: 100 * time.Millisecond, apiPoll: 100 * time.Millisecond}

const childEnv = "VMDNS_ENVTEST_CHILD" // set to the child's config.Options, as JSON

// TestMain makes this binary the controller when the parent test asks for it. Every restart in these tests is a
// new process, as it is in the cluster: lasso keeps package-level state (the workqueue metrics provider is set
// once, and a metrics flag is rewritten by each NewRegistry) that two runs in one process would share and race on.
func TestMain(m *testing.M) {
	if raw, ok := os.LookupEnv(childEnv); ok {
		os.Exit(child(raw))
	}
	logrus.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// child runs the controller with the options of the parent. It also ends when its stdin does: the parent holds the
// other end, which the system closes when the parent dies, even on a test timeout that runs no cleanup.
func child(raw string) int {
	var opts config.Options
	if err := json.Unmarshal([]byte(raw), &opts); err != nil {
		fmt.Fprintln(os.Stderr, "bad options:", err)
		return 2
	}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		fmt.Fprintln(os.Stderr, "the parent is gone")
		os.Exit(3)
	}()
	if err := run(signals.SetupSignalContext(), opts, fast); err != nil {
		fmt.Fprintln(os.Stderr, "run returned:", err)
		return 1
	}
	return 0
}

// process is one run of the controller, composed exactly as `vm-dns-controller` composes it.
type process struct {
	addr  string
	cmd   *exec.Cmd
	stdin io.Closer
	out   *syncBuffer
	done  chan error
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, l.Close()) }()
	return l.Addr().String()
}

// childOptions are the flags of a run: the zone and TTL of the chart, the static source, no leader election, a
// free port and a cluster-admin kubeconfig.
func childOptions(t *testing.T, env *testenv.Env) config.Options {
	t.Helper()
	return config.Options{
		Zone: "vms.example.com", RecordTTL: 300, StaticIPSource: true, NoLeaderElection: true,
		HTTPAddress: freeAddress(t), Kubeconfig: env.Kubeconfig(t),
	}
}

func startRun(t *testing.T, opts config.Options) *process {
	t.Helper()
	raw, err := json.Marshal(opts)
	require.NoError(t, err)
	p := &process{addr: opts.HTTPAddress, out: &syncBuffer{}, done: make(chan error, 1)}
	p.cmd = exec.Command(os.Args[0], "-test.run=^$")
	p.cmd.Env = append(os.Environ(), childEnv+"="+string(raw))
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	p.stdin, err = p.cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, p.cmd.Start())
	go func() { p.done <- p.cmd.Wait() }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill() // a no-op once it has exited
		err := <-p.done
		if t.Failed() {
			t.Logf("controller exit: %v, output:\n%s", err, p.out.String())
		}
	})
	return p
}

// stop sends the signal the kubelet sends.
func (p *process) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
}

// client opens a connection per request. A pooled client can keep a connection that never sent a request, and
// Shutdown leaves those open until they are 5 s old, the child's whole shutdown timeout.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

func (p *process) get(path string) (int, string) {
	resp, err := client.Get("http://" + p.addr + path)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (p *process) metrics() string { _, body := p.get("/metrics"); return body }

func (p *process) waitReady(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { status, _ := p.get("/readyz"); return status == http.StatusOK }, waitFor, tick)
}

// waitStarted waits until Start has returned: the cache collector is registered right after it.
func (p *process) waitStarted(t *testing.T) {
	t.Helper()
	series(t, p, `vmdns_dnsendpoints{state="managed"}`)
}

// exits waits for the process to end and returns what it printed and its exit error.
func (p *process) exits(t *testing.T) (output string, err error) {
	t.Helper()
	select {
	case err := <-p.done:
		p.done <- err // the cleanup waits on it too
		return p.out.String(), err
	case <-time.After(waitFor):
		t.Fatal("the process did not exit")
		return "", nil
	}
}

func series(t *testing.T, p *process, line string) string {
	t.Helper()
	var got string
	require.Eventually(t, func() bool {
		var ok bool
		got, ok = testenv.Series(p.metrics(), line)
		return ok
	}, waitFor, tick, "%s is not exposed", line)
	return got
}

func namespace(t *testing.T, env *testenv.Env) string {
	t.Helper()
	kube, err := kubernetes.NewForConfig(env.Cfg)
	require.NoError(t, err)
	ns, err := kube.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "t-"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	return ns.Name
}

// run checks its flags before it reads the kubeconfig, which here does not exist, so no row reaches a cluster.
func TestRunChecksTheFlagsFirst(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "kubeconfig")
	for _, tc := range []struct {
		name string
		opts config.Options
		want string
	}{
		{"no zone", config.Options{RecordTTL: 300}, "--zone"},
		{"invalid zone", config.Options{Zone: "bad_zone", RecordTTL: 300}, "--zone"},
		{"TTL 0", config.Options{Zone: "vms.example.com"}, "--record-ttl"},
		{"TTL above what the CRD accepts", config.Options{Zone: "vms.example.com", RecordTTL: math.MaxInt32 + 1}, "--record-ttl"},
		{"the largest TTL the CRD accepts", config.Options{Zone: "VMS.Example.COM.", RecordTTL: math.MaxInt32}, "load the kubeconfig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Kubeconfig = missing
			err := run(context.Background(), tc.opts, fast)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// A child must not outlive the test binary. When the parent dies, the system closes the parent's end of the
// child's stdin, which is what this test does by hand, and the child exits.
func TestTheChildEndsWithItsParent(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "http://`+freeAddress(t)+`"}}]
contexts: [{name: c, context: {cluster: c}}]
current-context: c
`), 0o600))
	p := startRun(t, config.Options{Zone: "vms.example.com", RecordTTL: 300, NoLeaderElection: true, HTTPAddress: freeAddress(t), Kubeconfig: kubeconfig})
	require.Eventually(t, func() bool { status, _ := p.get("/healthz"); return status == http.StatusOK }, waitFor, tick,
		"the child waits at the gate, as no apiserver answers")

	require.NoError(t, p.stdin.Close())

	output, err := p.exits(t)
	assert.Error(t, err)
	assert.Contains(t, output, "the parent is gone")
}

// Without the DNSEndpoint API the process stays alive and not ready, and the series that exist without it say 0.
// When the API appears it becomes ready and reports which sources discovery found. A second run with the static
// source off reports it as off.
func TestDNSEndpointCRDAbsentThenCreated(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD))
	p := startRun(t, childOptions(t, env))

	require.Eventually(t, func() bool { status, _ := p.get("/healthz"); return status == http.StatusOK }, waitFor, tick)
	require.Never(t, func() bool { status, _ := p.get("/readyz"); return status == http.StatusOK }, time.Second, tick)
	_, body := p.get("/metrics")
	for _, line := range []string{
		`vmdns_vms{state="published"}`, `vmdns_writes_total{verb="create"}`, `vmdns_reconcile_errors_total`,
		`vmdns_last_successful_reconcile_timestamp_seconds`,
	} {
		v, ok := testenv.Series(body, line)
		assert.True(t, ok, "%s must be exposed while the gate waits", line)
		assert.Equal(t, "0", v, line)
	}
	for _, name := range []string{"vmdns_source_enabled", "vmdns_dnsendpoints", "vmdns_records"} {
		assert.NotContains(t, body, name, "%s needs the API or the discovery result", name)
	}

	require.NoError(t, env.InstallCRDs(testenv.DNSEndpointCRD))
	p.waitReady(t)
	assert.Equal(t, "0", series(t, p, `vmdns_source_enabled{source="vmnetcfg"}`))
	assert.Equal(t, "0", series(t, p, `vmdns_source_enabled{source="kubeovn"}`))
	assert.Equal(t, "1", series(t, p, `vmdns_source_enabled{source="static"}`), "the static source follows the flag")

	// Start has returned once the controllers run: their queues report depth and the cache collector exists.
	require.Eventually(t, func() bool { return strings.Contains(p.metrics(), "workqueue_depth{") }, waitFor, tick,
		"workqueue_depth is missing: something called workqueue.SetProvider before the registry did")
	series(t, p, `vmdns_dnsendpoints{state="managed"}`)
	series(t, p, `vmdns_records{type="A"}`)

	p.stop(t)
	_, err := p.exits(t)
	assert.NoError(t, err, "a signal ends the process cleanly")

	opts := childOptions(t, env)
	opts.StaticIPSource = false
	off := startRun(t, opts)
	off.waitReady(t)
	assert.Equal(t, "0", series(t, off, `vmdns_source_enabled{source="static"}`), "the static source follows the flag")
}

// A SIGTERM while Start waits for the first cache sync is a normal stop: exit 0, not a fatal log, which in the
// leader would also skip the Lease release. This user may discover the APIs but not list them, so the sync never
// ends.
func TestASignalDuringTheFirstSyncStopsCleanly(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD, testenv.DNSEndpointCRD))
	opts := childOptions(t, env)
	opts.Kubeconfig = env.DiscoveryOnlyKubeconfig(t)
	p := startRun(t, opts)
	p.waitReady(t)
	require.Never(t, func() bool { return strings.Contains(p.metrics(), "vmdns_dnsendpoints") }, time.Second, tick,
		"Start returned, so the caches synced")

	p.stop(t)

	_, err := p.exits(t)
	assert.NoError(t, err)
}

// The vmnetcfg CRD appears after start: the process exits so that the kubelet restarts it, and the next run has
// the cache and uses it. Without leader election the exit carries the error.
func TestVMNetCfgCRDCreatedLaterRestartsWithTheCache(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD, testenv.DNSEndpointCRD))
	first := startRun(t, childOptions(t, env))
	first.waitReady(t)
	first.waitStarted(t)
	require.Equal(t, "0", series(t, first, `vmdns_source_enabled{source="vmnetcfg"}`))

	require.NoError(t, env.InstallCRDs(testenv.VMNetCfgCRD))
	output, err := first.exits(t)
	require.Error(t, err)
	assert.Contains(t, output, "served APIs changed")

	second := startRun(t, childOptions(t, env))
	second.waitReady(t)
	assert.Equal(t, "1", series(t, second, `vmdns_source_enabled{source="vmnetcfg"}`))

	ns := namespace(t, env)
	cs, err := versioned.NewForConfig(env.Cfg)
	require.NoError(t, err)
	vm, err := cs.KubevirtV1().VirtualMachines(ns).Create(context.Background(), testenv.VM(ns, "web"), metav1.CreateOptions{})
	require.NoError(t, err)
	testenv.CreateNetCfg(t, env.Cfg, vm, "10.3.0.1")
	requirePublished(t, cs, ns, "web", "10.3.0.1")
}

// Every Harvester serves kubeovn.io/v1 for configurations.kubeovn.io. Without ips the controller must start
// with no IP cache, and when ips appears it restarts with one.
func TestKubeOVNConfigurationsWithoutIPsThenIPsCreated(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD, testenv.DNSEndpointCRD, testenv.KubeOVNConfigCRD))
	first := startRun(t, childOptions(t, env))
	first.waitReady(t)
	first.waitStarted(t)
	assert.Equal(t, "0", series(t, first, `vmdns_source_enabled{source="kubeovn"}`))

	// Start finished and the handler runs: a VM gets its record although there is no ips cache.
	ns := namespace(t, env)
	cs, err := versioned.NewForConfig(env.Cfg)
	require.NoError(t, err)
	_, err = cs.KubevirtV1().VirtualMachines(ns).Create(context.Background(), testenv.WithStaticIP(testenv.VM(ns, "static"), "10.1.0.1"), metav1.CreateOptions{})
	require.NoError(t, err)
	requirePublished(t, cs, ns, "static", "10.1.0.1")

	require.NoError(t, env.InstallCRDs(testenv.KubeOVNIPCRD))
	output, err := first.exits(t)
	require.Error(t, err)
	assert.Contains(t, output, "served APIs changed")

	second := startRun(t, childOptions(t, env))
	second.waitReady(t)
	assert.Equal(t, "1", series(t, second, `vmdns_source_enabled{source="kubeovn"}`))
	_, err = cs.KubevirtV1().VirtualMachines(ns).Create(context.Background(), testenv.VM(ns, "ovn"), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.KubeovnV1().IPs().Create(context.Background(), testenv.KubeOVNIP(ns, "ovn", "10.4.0.1", ""), metav1.CreateOptions{})
	require.NoError(t, err)
	requirePublished(t, cs, ns, "ovn", "10.4.0.1")
}

func leaseHolder(t *testing.T, env *testenv.Env) string {
	t.Helper()
	kube, err := kubernetes.NewForConfig(env.Cfg)
	require.NoError(t, err)
	lease, err := kube.CoordinationV1().Leases("kube-system").Get(context.Background(), "vm-dns-controller", metav1.GetOptions{})
	require.NoError(t, err)
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

// The composition the Deployment runs. The process takes the Lease and publishes. When a served API changes, it
// exits through leader election, which exits 0, after it releases the Lease so that the next pod does not wait for
// it to expire. The zone is typed as a user may type it, and the records use its normalized form.
func TestWithLeaderElectionAnAPIChangeReleasesTheLease(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD, testenv.DNSEndpointCRD))
	opts := childOptions(t, env)
	opts.NoLeaderElection, opts.Zone = false, "VMS.Example.COM."
	p := startRun(t, opts)
	p.waitStarted(t)
	hostname, err := os.Hostname()
	require.NoError(t, err)
	assert.Equal(t, hostname, leaseHolder(t, env))

	ns := namespace(t, env)
	cs, err := versioned.NewForConfig(env.Cfg)
	require.NoError(t, err)
	_, err = cs.KubevirtV1().VirtualMachines(ns).Create(context.Background(), testenv.WithStaticIP(testenv.VM(ns, "web"), "10.1.0.1"), metav1.CreateOptions{})
	require.NoError(t, err)
	requirePublished(t, cs, ns, "web", "10.1.0.1")
	ep, err := cs.ExternaldnsV1alpha1().DNSEndpoints(ns).Get(context.Background(), "vm-web", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "web."+ns+".vms.example.com", ep.Spec.Endpoints[0].DNSName)

	require.NoError(t, env.InstallCRDs(testenv.VMNetCfgCRD))
	output, err := p.exits(t)
	assert.NoError(t, err)
	assert.Contains(t, output, "served APIs changed")
	assert.Empty(t, leaseHolder(t, env), "the Lease was not released")
}

// An HTTP address that cannot be bound ends the process with the error, with or without leader election.
func TestAnAddressInUseEndsTheProcessWithTheError(t *testing.T) {
	env := testenv.StartForTest(t)
	require.NoError(t, env.InstallCRDs(testenv.VMCRD, testenv.VMICRD, testenv.DNSEndpointCRD))
	for _, noLeaderElection := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-leader-election=%t", noLeaderElection), func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })
			opts := childOptions(t, env)
			opts.HTTPAddress, opts.NoLeaderElection = l.Addr().String(), noLeaderElection

			output, err := startRun(t, opts).exits(t)

			assert.Error(t, err)
			assert.Contains(t, output, "address already in use")
		})
	}
}

func requirePublished(t *testing.T, cs *versioned.Clientset, ns, vm, ip string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ep, err := cs.ExternaldnsV1alpha1().DNSEndpoints(ns).Get(context.Background(), "vm-"+vm, metav1.GetOptions{})
		return err == nil && len(ep.Spec.Endpoints) == 1 && ep.Spec.Endpoints[0].Targets[0] == ip
	}, waitFor, tick, "no record of %s", vm)
}
