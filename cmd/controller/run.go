package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rancher/wrangler/v3/pkg/leader"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/discovery"

	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/controller"
	"github.com/gusraggio/vm-dns-controller/pkg/dns"
	"github.com/gusraggio/vm-dns-controller/pkg/metrics"
	"github.com/gusraggio/vm-dns-controller/pkg/server"
)

// Not a flag: at 1k to 10k VMs two workers kept up with the client limit of 20 QPS, which set the pace.
const threadiness = 2

// timing holds the waits that the envtest suite shortens.
type timing struct{ gateMin, gateMax, apiPoll time.Duration }

var defaultTiming = timing{gateMin: time.Second, gateMax: time.Minute, apiPoll: time.Minute}

func run(ctx context.Context, opts config.Options, tm timing) error {
	zone, err := dns.NormalizeZone(opts.Zone)
	if err != nil {
		return fmt.Errorf("--zone: %w", err)
	}
	opts.Zone = zone
	// The DNSEndpoint CRD caps recordTTL at the RFC 2181 maximum: a larger value would get every write rejected.
	if opts.RecordTTL < 1 || opts.RecordTTL > math.MaxInt32 {
		return errors.New("--record-ttl must be between 1 and 2147483647")
	}
	cfg, err := config.RESTConfig(opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("load the kubeconfig: %w", err)
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("build the discovery client: %w", err)
	}
	logrus.Infof("Starting VM DNS Controller %s for zone %s", AppVersion, zone)

	// The registry must exist before any factory: workqueue.SetProvider only applies to queues created later.
	reg := metrics.NewRegistry()
	mets := metrics.New(reg)
	srv := server.New(opts.HTTPAddress, reg)

	eg, ctx := errgroup.WithContext(ctx)
	// The only server start: /healthz must answer while the discovery gate waits, or the liveness probe loops.
	eg.Go(func() error { return srv.Run(ctx) })
	eg.Go(func() error {
		apis, err := config.WaitForDNSEndpoint(ctx, dc, tm.gateMin, tm.gateMax)
		if err != nil {
			return err
		}
		srv.SetReady()
		mets.SetSourceEnabled(map[string]bool{"vmnetcfg": apis.VMNetCfg, "kubeovn": apis.KubeOVNIP, "static": opts.StaticIPSource})

		m, err := config.SetupManagement(ctx, cfg, apis, opts, mets)
		if err != nil {
			return fmt.Errorf("build the controllers: %w", err)
		}

		// An API that appears or goes away changes which caches must exist: end the process and let the kubelet restart it.
		eg.Go(func() error { return config.WaitForAPIChange(ctx, dc, apis, tm.apiPoll) })

		callback := func(ctx context.Context) {
			if err := m.Register(ctx, controller.RegisterFuncList); err != nil {
				logrus.Fatalf("register the controllers: %v", err)
			}
			if err := m.Start(threadiness); err != nil {
				if ctx.Err() != nil {
					// Stopped during the first sync: a normal exit, and a fatal one would skip the Lease release.
					return
				}
				logrus.Fatalf("start the controllers: %v", err)
			}
			// The caches are the ones Register created: they are shared, so asking again after Start adds no informer.
			reg.MustRegister(metrics.NewEndpointCollector(
				m.DNSFactory.Externaldns().V1alpha1().DNSEndpoint().Cache(),
				m.KubeVirtFactory.Kubevirt().V1().VirtualMachine().Cache()))
			<-ctx.Done()
		}
		if opts.NoLeaderElection {
			callback(ctx)
			return nil
		}
		leader.RunOrDie(ctx, "kube-system", "vm-dns-controller", m.ClientSet, callback)
		return nil
	})

	if err := eg.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	logrus.Info("finished clean")
	return nil
}
