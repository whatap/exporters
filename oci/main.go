// Command oci_metrics_exporter reads Oracle Cloud Infrastructure (OCI)
// Monitoring metrics through the REST API and serves the newest datapoint of
// every metric stream in the Prometheus text format, so WhaTap OpenAgent (or
// any Prometheus-compatible scraper) can collect it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/whatap/oci_metrics_exporter/collector"
	"github.com/whatap/oci_metrics_exporter/config"
	"github.com/whatap/oci_metrics_exporter/model"
	"github.com/whatap/oci_metrics_exporter/ociapi"
	"github.com/whatap/oci_metrics_exporter/ocisign"
)

const (
	defaultConfigFile = "oci.yml"
	readHeaderTimeout = 5 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 5 * time.Second
	listTimeout       = 5 * time.Minute
)

// Injected by build.sh with -ldflags "-X main.version=... -X main.releaseDate=...".
var (
	version     = "dev"
	releaseDate = "unknown"
)

type options struct {
	configFile    string
	listenAddress string
	checkConfig   bool
	listMetrics   bool
	showVersion   bool
}

func versionLine() string {
	return fmt.Sprintf("oci_metrics_exporter version %s (released %s)", version, releaseDate)
}

func parseOptions(args []string, usage io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("oci_metrics_exporter", flag.ContinueOnError)
	flags.SetOutput(usage)
	flags.StringVar(&o.configFile, "config.file", defaultConfigFile, "Path of the configuration file")
	flags.StringVar(&o.listenAddress, "web.listen-address", "", "HTTP listen address; overrides listen_address of the configuration file")
	flags.BoolVar(&o.checkConfig, "config.check", false, "Validate the configuration file and the private key, then exit")
	flags.BoolVar(&o.listMetrics, "list.metrics", false, "Print the metric names OCI reports for every configured target, then exit")
	flags.BoolVar(&o.showVersion, "version", false, "Print version and exit")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() != 0 {
		return o, errors.New("positional arguments are not supported")
	}
	if o.checkConfig && o.listMetrics {
		return o, errors.New("-config.check and -list.metrics cannot be combined")
	}
	return o, nil
}

func main() {
	o, err := parseOptions(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "oci_metrics_exporter:", err)
		os.Exit(2)
	}
	if o.showVersion {
		fmt.Println(versionLine())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, o, os.Stdout, log.New(os.Stderr, "", log.LstdFlags|log.LUTC)); err != nil {
		fmt.Fprintln(os.Stderr, "oci_metrics_exporter:", err)
		os.Exit(1)
	}
}

// run loads the configuration and executes the selected mode. It never writes
// an OCID, a fingerprint or key material to out or logger.
func run(ctx context.Context, o options, out io.Writer, logger *log.Logger) error {
	cfg, err := config.Load(o.configFile)
	if err != nil {
		return err
	}
	key, err := ocisign.LoadKeyFile(cfg.Auth.PrivateKeyFile)
	if err != nil {
		return err
	}
	signer, err := ocisign.New(ocisign.Credentials{
		TenancyOCID:   cfg.Auth.TenancyOCID,
		UserOCID:      cfg.Auth.UserOCID,
		Fingerprint:   cfg.Auth.Fingerprint,
		PrivateKeyPEM: key,
	})
	if err != nil {
		return err
	}
	jobs := cfg.Jobs()
	if o.checkConfig {
		fmt.Fprintf(out, "configuration ok: %d targets, %d queries per round, interval %s\n", len(cfg.Targets), len(jobs), cfg.Interval)
		return nil
	}
	api, err := ociapi.New(clientOptions(cfg, signer))
	if err != nil {
		return err
	}
	if o.listMetrics {
		lctx, cancel := context.WithTimeout(ctx, listTimeout)
		defer cancel()
		return listMetrics(lctx, api, cfg.Targets, out)
	}
	col, err := collector.New(api, jobs, collectorOptions(cfg))
	if err != nil {
		return err
	}
	addr := cfg.ListenAddress
	if o.listenAddress != "" {
		addr = o.listenAddress
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	logger.Printf("%s: listening on %s, %d queries every %s", versionLine(), ln.Addr(), len(jobs), cfg.Interval)
	return serve(ctx, ln, col, scheduleOf(cfg), logger)
}

func clientOptions(cfg *config.Config, signer model.Signer) ociapi.Options {
	return ociapi.Options{Signer: signer, MaxRequestsPerSecond: cfg.MaxRequestsPerSecond}
}

func collectorOptions(cfg *config.Config) collector.Options {
	return collector.Options{Interval: cfg.Interval, Delay: cfg.Delay, Version: version}
}

// refresher is the part of the collector the serving loop needs.
type refresher interface {
	Refresh(ctx context.Context) error
	ServeHTTP(w http.ResponseWriter, r *http.Request)
}

// schedule says when rounds begin and how long one may take.
type schedule struct {
	interval time.Duration
	delay    time.Duration
	timeout  time.Duration
}

func scheduleOf(cfg *config.Config) schedule {
	return schedule{interval: cfg.Interval, delay: cfg.Delay, timeout: cfg.Timeout}
}

// next returns when the round that follows one begun at now is due. The
// collector reads up to the last interval boundary at or before now-delay, so
// a new point can appear only when that boundary moves. Rounds begin shortly
// after it does, whenever the process was started: a round on a free-running
// ticker would publish every point up to one interval later. The margin of 1%
// of the interval keeps a small clock step from reading the previous window
// again.
func (s schedule) next(now time.Time) time.Time {
	boundary := now.Add(-s.delay).UnixNano()/int64(s.interval) + 1
	return time.Unix(0, boundary*int64(s.interval)).Add(s.delay + s.interval/100)
}

// wait returns how long to wait after a round that began at started and took
// elapsed. When the window moved during the round, the result is not positive
// and the next round begins at once. The end of the round is a duration, not a
// second reading of the wall clock: a clock set back by an hour while the round
// ran would otherwise stop collection for an hour.
func (s schedule) wait(started time.Time, elapsed time.Duration) time.Duration {
	return s.next(started).Sub(started) - elapsed
}

// serve answers /metrics from the collector snapshot and refreshes the
// snapshot once at start and then on the schedule until ctx is done.
func serve(ctx context.Context, ln net.Listener, col refresher, s schedule, logger *log.Logger) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", col)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		refreshLoop(loopCtx, col, s, logger)
	}()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	var err error
	select {
	case serr := <-serveErr:
		err = fmt.Errorf("http server: %w", serr)
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		if serr := srv.Shutdown(sctx); serr != nil {
			err = fmt.Errorf("http shutdown: %w", serr)
		}
		cancel()
	}
	stopLoop()
	<-loopDone
	return err
}

func refreshLoop(ctx context.Context, col refresher, s schedule, logger *log.Logger) {
	for {
		rctx, cancel := context.WithTimeout(ctx, s.timeout)
		started := time.Now()
		err := col.Refresh(rctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// The collector error carries job positions and failure classes only.
			logger.Printf("refresh failed after %s: %v", time.Since(started).Round(time.Millisecond), err)
		} else {
			logger.Printf("refresh ok in %s", time.Since(started).Round(time.Millisecond))
		}
		wait := time.NewTimer(s.wait(started, time.Since(started)))
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
	}
}

// listMetrics prints, for every configured target and region, the metric
// names OCI reports and how many streams (dimension sets) each has. It prints
// the position of the target instead of its compartment OCID.
func listMetrics(ctx context.Context, api model.API, targets []config.Target, out io.Writer) error {
	for ti, t := range targets {
		for _, region := range t.Regions {
			refs, err := api.ListMetrics(ctx, region, t.CompartmentOCID, t.Namespace, t.CompartmentInSubtree)
			if err != nil {
				return fmt.Errorf("target %d (%s, %s): %w", ti+1, region, t.Namespace, err)
			}
			counts := make(map[string]int)
			for _, r := range refs {
				if t.ResourceGroup != "" && r.ResourceGroup != t.ResourceGroup {
					continue
				}
				counts[r.Name]++
			}
			names := make([]string, 0, len(counts))
			for n := range counts {
				names = append(names, n)
			}
			sort.Strings(names)
			configured := make(map[string]bool, len(t.Metrics))
			for _, m := range t.Metrics {
				configured[m.Name] = true
			}
			fmt.Fprintf(out, "target %d region %s namespace %s: %d metric names\n", ti+1, region, t.Namespace, len(names))
			for _, n := range names {
				mark := " "
				if configured[n] {
					mark = "*"
				}
				fmt.Fprintf(out, "  %s %-40s streams=%d\n", mark, n, counts[n])
			}
			for _, m := range t.Metrics {
				if _, ok := counts[m.Name]; !ok {
					fmt.Fprintf(out, "  ! %-40s configured but not reported by OCI\n", m.Name)
				}
			}
		}
	}
	return nil
}
