// Package envtest runs the controller against a real kube-apiserver with the exact CRDs of a Harvester
// v1.10 cluster and of external-dns v0.24.0. It skips when KUBEBUILDER_ASSETS is unset.
package envtest

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/gusraggio/vm-dns-controller/pkg/generated/clientset/versioned"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// shared is one apiserver with every CRD installed. Each test works in namespaces of its own.
var shared *testenv.Env

func TestMain(m *testing.M) {
	if !testenv.Available() {
		os.Exit(m.Run())
	}
	env, err := testenv.Start()
	if err == nil {
		err = env.InstallCRDs(testenv.AllCRDs...)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	shared = env
	code := m.Run()
	env.Stop()
	os.Exit(code)
}

const (
	waitFor = 30 * time.Second
	tick    = 50 * time.Millisecond
)

func clients(t *testing.T) *versioned.Clientset {
	t.Helper()
	testenv.SkipUnlessAvailable(t)
	cs, err := versioned.NewForConfig(shared.Cfg)
	require.NoError(t, err)
	return cs
}

// newNamespace creates a namespace named prefix, or "t-", plus five random characters, so a test can run again in
// the same apiserver. The apiserver cuts a prefix to 58 characters, so a long one gives a name of 63, the most
// a namespace can have.
func newNamespace(t *testing.T, prefix string) string {
	t.Helper()
	testenv.SkipUnlessAvailable(t)
	kube, err := kubernetes.NewForConfig(shared.Cfg)
	require.NoError(t, err)
	if prefix == "" {
		prefix = "t-"
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	got, err := kube.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{})
	require.NoError(t, err)
	return got.Name
}
