package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Abdelwahab313/flotilla-stream/internal/telemetry"
	"github.com/Abdelwahab313/flotilla-stream/simulator/internal/fleet"
	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

const (
	service       = "simulator"
	reportPeriod  = time.Second
	summaryPeriod = 10 * time.Second
)

type report struct {
	FleetID  string    `json:"fleet_id"`
	DriverID string    `json:"driver_id"`
	Seq      int64     `json:"seq"`
	DeviceTS time.Time `json:"device_ts"`
	Lat      float64   `json:"lat"`
	Lon      float64   `json:"lon"`
}

func main() {
	if err := run(); err != nil {
		slog.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run() error {
	n := flag.Int("drivers", 1, "number of simulated drivers")
	district := flag.String("district", roadgraph.Default, fmt.Sprintf("district to drive, one of %v", roadgraph.Districts()))
	seed := flag.Uint64("seed", 1, "seed for start points, destinations, waits and report phases")
	flag.Parse()
	if *n < 1 {
		return fmt.Errorf("-drivers %d: need at least 1", *n)
	}
	g, err := roadgraph.Load(*district)
	if err != nil {
		return err
	}
	drivers, err := fleet.New(g, *n, *seed)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := telemetry.Setup(ctx, service)
	if err != nil {
		return err
	}
	defer shutdownTracing()

	url := getenv("INGEST_URL", "http://127.0.0.1:8081/v1/positions")
	token := getenv("INGEST_TOKEN", "dev-token")
	fleetID := getenv("FLEET_ID", "fleet-demo")

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = *n
	tr.MaxIdleConnsPerHost = *n
	hc := &http.Client{Timeout: 5 * time.Second, Transport: otelhttp.NewTransport(tr)}
	tracer := otel.Tracer(service)

	// Until device sessions arrive (decision 4, R1), each driver's sequence starts
	// at boot time so a restarted simulator is not held behind its previous run's seq.
	bootSeq := time.Now().UnixMilli()
	slog.Info("reporting", "url", url, "fleet_id", fleetID, "district", *district, "drivers", *n, "seed", *seed, "first_seq", bootSeq)

	// sent counts reports posted (answered or not), failed those of them not
	// answered 202, missed the report periods a driver skipped because a send
	// blocked past its tick.
	var sent, failed, missed atomic.Int64
	var lastErr atomic.Pointer[string]
	phases := rand.New(rand.NewPCG(*seed, math.MaxUint64))
	var wg sync.WaitGroup
	for _, d := range drivers {
		// Spread the drivers over the first second so they do not all send on the same tick.
		phase := time.Duration(phases.Int64N(int64(reportPeriod)))
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(phase):
			}
			start := time.Now()
			tick := time.NewTicker(reportPeriod)
			defer tick.Stop()
			var behind int64
			for k := int64(0); ; k++ {
				// Period k is due at start + k periods; being in a later period
				// when report k goes out means the periods in between had no report.
				if b := int64(time.Since(start)/reportPeriod) - k; b > behind {
					missed.Add(b - behind)
					behind = b
				}
				p := d.Step()
				r := report{FleetID: fleetID, DriverID: d.ID, Seq: bootSeq + k, DeviceTS: time.Now().UTC(), Lat: p.Lat, Lon: p.Lon}
				err := send(ctx, hc, tracer, url, token, r)
				if err != nil && ctx.Err() != nil {
					return
				}
				if err != nil {
					msg := err.Error()
					lastErr.Store(&msg)
					failed.Add(1)
				}
				sent.Add(1)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}

	summary := time.NewTicker(summaryPeriod)
	defer summary.Stop()
	var loggedFailed, loggedMissed int64
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			slog.Info("reports at shutdown", "sent_total", sent.Load(), "failed_total", failed.Load(), "missed_total", missed.Load())
			return nil
		case <-summary.C:
			f, m := failed.Load(), missed.Load()
			if f > loggedFailed || m > loggedMissed {
				var last string
				if p := lastErr.Load(); p != nil {
					last = *p
				}
				slog.Warn("reports failed or missed", "failed", f-loggedFailed, "missed", m-loggedMissed,
					"sent_total", sent.Load(), "failed_total", f, "missed_total", m, "last_err", last)
				loggedFailed, loggedMissed = f, m
			}
		}
	}
}

func send(ctx context.Context, hc *http.Client, tracer trace.Tracer, url, token string, r report) error {
	ctx, span := tracer.Start(ctx, "simulator.report", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("driver.id", r.DriverID), attribute.Int64("position.seq", r.Seq)))
	defer span.End()

	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		span.SetStatus(codes.Error, "post")
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusAccepted {
		span.SetStatus(codes.Error, resp.Status)
		return fmt.Errorf("ingest answered %s", resp.Status)
	}
	return nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
