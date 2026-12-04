package main

import (
	"os"

	"github.com/rancher/wrangler/v3/pkg/signals"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/gusraggio/vm-dns-controller/pkg/config"
)

var options config.Options

var rootCmd = &cobra.Command{
	Use:   "vm-dns-controller",
	Short: "VM DNS Controller",
	Long: `VM DNS Controller

	The VM DNS controller publishes the addresses of each opted-in
	VirtualMachine as A and AAAA records named <name>.<namespace>.<zone>,
	in an ExternalDNS DNSEndpoint vm-<name> in the namespace of the VM.
	`,
	Version:       AppVersion,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		logrus.SetOutput(os.Stdout)
		if options.Debug {
			logrus.SetLevel(logrus.DebugLevel)
		}
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return run(signals.SetupSignalContext(), options, defaultTiming)
	},
}

func init() {
	rootCmd.Flags().StringVar(&options.Zone, "zone", os.Getenv("VMDNS_ZONE"), "DNS zone of every record, for example vms.dc1.example.com (required)")
	rootCmd.Flags().Int64Var(&options.RecordTTL, "record-ttl", 300, "recordTTL, in seconds, of every endpoint")
	rootCmd.Flags().BoolVar(&options.StaticIPSource, "static-ip-source", false, "also take addresses from the static-ip.harvesterhci.io/<nic> annotations")
	rootCmd.PersistentFlags().BoolVar(&options.Debug, "debug", false, "set logging level to debug")
	rootCmd.Flags().BoolVar(&options.NoLeaderElection, "no-leader-election", false, "run with leader election disabled (development only)")
	rootCmd.Flags().StringVar(&options.Kubeconfig, "kubeconfig", "", "path to a kubeconfig; if empty, $KUBECONFIG or ~/.kube/config, falling back to the in-cluster configuration")
	rootCmd.Flags().StringVar(&options.HTTPAddress, "http-address", ":8080", "address of the /healthz, /readyz and /metrics server")
}

func execute() {
	cobra.CheckErr(rootCmd.Execute())
}
