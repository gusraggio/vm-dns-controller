package config

import (
	"context"
	"time"

	"github.com/rancher/lasso/pkg/controller"
	"github.com/rancher/wrangler/v3/pkg/generic"
	"github.com/rancher/wrangler/v3/pkg/schemes"
	"github.com/rancher/wrangler/v3/pkg/start"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	kubeovnv1 "github.com/gusraggio/vm-dns-controller/pkg/apis/kubeovn.io/v1"
	networkv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/network.harvesterhci.io/v1alpha1"
	ctlexternaldns "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/externaldns.k8s.io"
	ctlkubeovn "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubeovn.io"
	ctlkubevirt "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/kubevirt.io"
	ctlnetwork "github.com/gusraggio/vm-dns-controller/pkg/generated/controllers/network.harvesterhci.io"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
)

const (
	userAgent = "vm-dns-controller"

	// Not flags. At 1k to 10k VMs the QPS only set how long a bulk load took (writes / 20 seconds), and a default
	// ExternalDNS, at 5 QPS, takes longer than that to publish. The timeout covers one List page.
	restQPS     = 20
	restBurst   = 40
	restTimeout = 60 * time.Second
)

var (
	// kubevirt.io/v1 must be here: without it the recorder cannot build the VM reference and drops every event.
	localSchemeBuilder = runtime.SchemeBuilder{
		dnsv1alpha1.AddToScheme,
		networkv1alpha1.AddToScheme,
		kubeovnv1.AddToScheme,
		kubevirtv1.AddToScheme,
	}
	AddToScheme = localSchemeBuilder.AddToScheme
	Scheme      = runtime.NewScheme()
)

func init() {
	utilruntime.Must(AddToScheme(Scheme))
	utilruntime.Must(schemes.AddToScheme(Scheme))
}

type RegisterFunc func(context.Context, *Management) error

type Options struct {
	Zone                                    string
	RecordTTL                               int64
	StaticIPSource, NoLeaderElection, Debug bool
	HTTPAddress, Kubeconfig                 string
}

type Management struct {
	ctx context.Context

	ControllerFactory controller.SharedControllerFactory
	KubeVirtFactory   *ctlkubevirt.Factory
	DNSFactory        *ctlexternaldns.Factory
	NetworkFactory    *ctlnetwork.Factory // always created; its controllers are touched only if APIs.VMNetCfg
	KubeOVNFactory    *ctlkubeovn.Factory // same, with APIs.KubeOVNIP
	ClientSet         *kubernetes.Clientset
	Metrics           *metrics.Metrics // created before the discovery gate, so the series exist while it waits
	APIs              APIs
	Options           Options

	starters []start.Starter
}

// RESTConfig loads the in-cluster or kubeconfig settings. wrangler clients set no FieldManager, so the
// apiserver falls back to the User-Agent.
func RESTConfig(kubeconfig string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.UserAgent = userAgent
	cfg.QPS = restQPS
	cfg.Burst = restBurst
	cfg.Timeout = restTimeout
	return cfg, nil
}

func (m *Management) Start(threadiness int) error {
	return start.All(m.ctx, threadiness, m.starters...)
}

func (m *Management) Register(ctx context.Context, funcs []RegisterFunc) error {
	for _, f := range funcs {
		if err := f(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// NewRecorder returns a recorder whose broadcaster stops with the Management context.
func (m *Management) NewRecorder(component, namespace, node string) record.EventRecorder {
	broadcaster := record.NewBroadcaster(record.WithContext(m.ctx))
	broadcaster.StartLogging(logrus.Infof)
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: m.ClientSet.CoreV1().Events(namespace)})
	return broadcaster.NewRecorder(Scheme, corev1.EventSource{Component: component, Host: node})
}

// SetupManagement builds the factories. It only creates them: a controller or cache of an API that is not
// served must not be touched, because wrangler would wait for its informer forever.
func SetupManagement(ctx context.Context, cfg *rest.Config, apis APIs, opts Options, mets *metrics.Metrics) (*Management, error) {
	factory, err := controller.NewSharedControllerFactoryFromConfig(cfg, Scheme)
	if err != nil {
		return nil, err
	}
	fopts := &generic.FactoryOptions{SharedControllerFactory: factory}

	m := &Management{ctx: ctx, ControllerFactory: factory, Metrics: mets, APIs: apis, Options: opts}

	if m.KubeVirtFactory, err = ctlkubevirt.NewFactoryFromConfigWithOptions(cfg, fopts); err != nil {
		return nil, err
	}
	if m.DNSFactory, err = ctlexternaldns.NewFactoryFromConfigWithOptions(cfg, fopts); err != nil {
		return nil, err
	}
	if m.NetworkFactory, err = ctlnetwork.NewFactoryFromConfigWithOptions(cfg, fopts); err != nil {
		return nil, err
	}
	if m.KubeOVNFactory, err = ctlkubeovn.NewFactoryFromConfigWithOptions(cfg, fopts); err != nil {
		return nil, err
	}
	m.starters = []start.Starter{m.KubeVirtFactory, m.DNSFactory, m.NetworkFactory, m.KubeOVNFactory}

	if m.ClientSet, err = kubernetes.NewForConfig(cfg); err != nil {
		return nil, err
	}
	return m, nil
}
