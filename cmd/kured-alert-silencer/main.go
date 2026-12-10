package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/prometheus/common/version"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/trustyou/kured-alert-silencer/pkg/kured"
	"github.com/trustyou/kured-alert-silencer/pkg/silence"

	v1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

var (
	// Command line flags
	dsName              string
	dsNamespace         string
	lockAnnotation      string
	logFormat           string
	logLevel            string
	alertmanagerURL     string
	silenceDuration     string
	recoveryGrace       string
	lease               string
	silenceMatchersJSON string
	showVersion         bool
)

const (
	// KuredNodeLockAnnotation is the canonical string value for the kured node-lock annotation
	KuredNodeLockAnnotation string = "weave.works/kured-node-lock"
	EnvPrefix                      = "KURED_ALERT_SILENCER"
	// reconcileInterval is the tick that re-checks every lock between DaemonSet events: node
	// changes (reboot, Ready, uncordon) do not touch the DaemonSet
	reconcileInterval = 30 * time.Second
	// minLease keeps a lease long enough to be extended at least once before it runs out: an
	// extension happens when under half a lease is left, checked every reconcileInterval
	minLease = 4 * reconcileInterval
)

// flagToEnvVar converts command flag name to equivalent environment variable name
func flagToEnvVar(flag string) string {
	envVarSuffix := strings.ToUpper(strings.ReplaceAll(flag, "-", "_"))
	return fmt.Sprintf("%s_%s", EnvPrefix, envVarSuffix)
}

// bindFlags binds each cobra flag to its associated viper configuration (environment variable)
func bindFlags(cmd *cobra.Command, v *viper.Viper) {
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		// Environment variables can't have dashes in them, so bind them to their equivalent keys with underscores
		if strings.Contains(f.Name, "-") {
			v.BindEnv(f.Name, flagToEnvVar(f.Name))
		}

		// Apply the viper config value to the flag when the flag is not set and viper has a value
		if !f.Changed && v.IsSet(f.Name) {
			val := v.Get(f.Name)
			log.Infof("Binding %s command flag to environment variable: %s", f.Name, flagToEnvVar(f.Name))
			cmd.Flags().Set(f.Name, fmt.Sprintf("%v", val))
		}
	})
}

// bindViper initializes viper and binds command flags with environment variables
func bindViper(cmd *cobra.Command, args []string) error {
	v := viper.New()

	v.SetEnvPrefix(EnvPrefix)
	v.AutomaticEnv()
	bindFlags(cmd, v)

	return nil
}

// NewRootCommand construct the Cobra root command
func NewRootCommand() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:               "kured-alert-silencer",
		Short:             "An opinionated way of silencing alerts while Kured reboot k8s nodes.",
		PersistentPreRunE: bindViper,
		Run:               root,
	}

	rootCmd.PersistentFlags().StringVar(&dsNamespace, "ds-namespace", "kube-system",
		"namespace containing daemonset on which Kured place the lock")
	rootCmd.PersistentFlags().StringVar(&dsName, "ds-name", "kured",
		"name of daemonset on which to place lock")
	rootCmd.PersistentFlags().StringVar(&lockAnnotation, "lock-annotation", KuredNodeLockAnnotation,
		"annotation in which to record locking node")
	rootCmd.PersistentFlags().StringVar(&logFormat, "log-format", "text",
		"use text or json log format")
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "info",
		"debug, info, warn, error, fatal, or panic")
	rootCmd.PersistentFlags().StringVar(&alertmanagerURL, "alertmanager-url", "http://localhost:9093",
		"Alertmanager URL to silence alerts")
	rootCmd.PersistentFlags().StringVar(&silenceDuration, "silence-duration", "2h",
		"Maximum silence duration: silences never last past the lock creation plus this, in Go duration format (e.g. 1h, 2h30m)")
	rootCmd.PersistentFlags().StringVar(&recoveryGrace, "recovery-grace", "15m",
		"How long silences stay after the rebooted node is Ready and uncordoned again, in Go duration format")
	rootCmd.PersistentFlags().StringVar(&lease, "lease", "10m",
		"Silences are written to end this far ahead and extended while needed, so they run out within one lease if the silencer stops (minimum 2m)")
	rootCmd.PersistentFlags().StringVar(
		&silenceMatchersJSON,
		"silence-matchers-json",
		`[{"name": "instance", "value": "{{.NodeName}}", "isRegex": false}]`,
		`JSON list, one silence per item. An item is a matcher object, a silence on that one matcher, `+
			`or a list of matcher objects, one silence on all of them. Values are Go templates with {{.NodeName}}. `+
			`Example: [{"name": "node", "value": "{{.NodeName}}", "isRegex": false}, `+
			`[{"name": "alertname", "value": "OSDDown", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false}]]`)
	rootCmd.PersistentFlags().BoolVar(&showVersion, "version", false, "Show version and exit")
	return rootCmd
}

func main() {
	cmd := NewRootCommand()

	if err := cmd.Execute(); err != nil {
		log.Fatal(err)
	}
}

func root(cmd *cobra.Command, args []string) {
	if showVersion {
		fmt.Print(version.Print("kured-alert-silencer"))
		os.Exit(0)
	}

	level, err := log.ParseLevel(logLevel)
	if err != nil {
		log.Fatal(err)
	}
	log.SetLevel(level)

	if logFormat == "json" {
		log.SetFormatter(&log.JSONFormatter{})
	}

	log.Info("Kured Alert Silencer starting")

	log.Infof("Kured daemon set namespace: %s", dsNamespace)
	log.Infof("Kured daemon set name: %s", dsName)
	log.Infof("Alertmanager URL: %s", alertmanagerURL)
	log.Infof("lock annotation: %s", lockAnnotation)
	log.Infof("silence duration (maximum): %s", silenceDuration)
	log.Infof("recovery grace: %s", recoveryGrace)
	log.Infof("lease: %s", lease)
	log.Infof("silence matchers JSON: %s", silenceMatchersJSON)

	timing, err := parseTiming(silenceDuration, recoveryGrace, lease)
	if err != nil {
		log.Fatal(err)
	}

	matchersConfig, err := silence.ParseConfig(silenceMatchersJSON)
	if err != nil {
		log.WithError(err).Fatal("invalid --silence-matchers-json")
	}

	ctx := context.Background()
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}

	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}

	alertmanager, err := silence.NewAlertmanagerClient(alertmanagerURL)
	if err != nil {
		log.WithError(err).Fatal("failed to initialize Alertmanager client")
	}

	reconciler := &silence.Reconciler{
		Alertmanager: alertmanager,
		Config:       matchersConfig,
		Timing:       timing,
		Nodes:        nodeGetter(client),
		Now:          time.Now,
	}

	reconcile := func(ds *v1.DaemonSet) {
		locks, err := kured.ParseLocks(ds, lockAnnotation)
		if err != nil {
			log.WithError(err).Error("failed to extract locks from DaemonSet annotation")
			return
		}
		if err := reconciler.Reconcile(ctx, locks); err != nil {
			log.WithError(err).Error("reconcile failed")
		}
	}

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	for {
		log.Info("watching DaemonSet")

		watcher, err := client.AppsV1().DaemonSets(dsNamespace).Watch(ctx, metav1.ListOptions{
			FieldSelector: fields.OneTermEqualSelector("metadata.name", dsName).String(),
		})
		if err != nil {
			log.WithError(err).Error("failed to create DaemonSet watcher, retrying...")
			time.Sleep(5 * time.Second)
			continue
		}

		watchEvents(ctx, client, watcher, ticker.C, reconcile)
		watcher.Stop()
	}
}

// watchEvents reconciles on every DaemonSet event and on every tick, until the watch ends
func watchEvents(ctx context.Context, client kubernetes.Interface, watcher watch.Interface, tick <-chan time.Time, reconcile func(*v1.DaemonSet)) {
	for {
		select {
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return
			}
			switch event.Type {
			case watch.Added, watch.Modified:
				reconcile(event.Object.(*v1.DaemonSet))
			case watch.Deleted:
				log.Info("daemonSet deleted")
				reconcile(&v1.DaemonSet{})
			case watch.Error:
				log.WithField("status", event.Object).Error("error watching DaemonSet, restarting watch...")
				return
			}

		case <-tick:
			getCtx, cancel := context.WithTimeout(ctx, silence.DefaultCallTimeout)
			ds, err := client.AppsV1().DaemonSets(dsNamespace).Get(getCtx, dsName, metav1.GetOptions{})
			cancel()
			if apierrors.IsNotFound(err) {
				ds = &v1.DaemonSet{}
			} else if err != nil {
				log.WithError(err).Error("failed to get DaemonSet, skipping this pass")
				continue
			}
			reconcile(ds)
		}
	}
}

// nodeGetter reads nodes for the reconciler; a forbidden read degrades it (ADR-0001, D8)
func nodeGetter(client kubernetes.Interface) silence.NodeGetter {
	return func(ctx context.Context, name string) (kured.NodeState, error) {
		node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return kured.NodeState{Found: false}, nil
		}
		if apierrors.IsForbidden(err) {
			return kured.NodeState{}, silence.NodeForbidden(err)
		}
		if err != nil {
			return kured.NodeState{}, err
		}
		return kured.NodeStateFromNode(node), nil
	}
}

// parseTiming parses and checks the duration flags
func parseTiming(silenceDuration, recoveryGrace, lease string) (silence.Timing, error) {
	var timing silence.Timing
	var err error

	if timing.Cap, err = time.ParseDuration(silenceDuration); err != nil {
		return timing, fmt.Errorf("--silence-duration: %w", err)
	}
	if timing.Grace, err = time.ParseDuration(recoveryGrace); err != nil {
		return timing, fmt.Errorf("--recovery-grace: %w", err)
	}
	if timing.Lease, err = time.ParseDuration(lease); err != nil {
		return timing, fmt.Errorf("--lease: %w", err)
	}

	if timing.Cap <= 0 {
		return timing, fmt.Errorf("--silence-duration must be positive, got %s", timing.Cap)
	}
	if timing.Grace < 0 {
		return timing, fmt.Errorf("--recovery-grace must not be negative, got %s", timing.Grace)
	}
	if timing.Lease < minLease {
		return timing, fmt.Errorf("--lease must be at least %s, got %s", minLease, timing.Lease)
	}
	return timing, nil
}
