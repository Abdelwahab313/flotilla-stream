// Command onroad checks, after a run, that every projected driver position in
// Redis lies within -max-m metres of an edge of the district's road graph.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

type driverPos struct {
	ID       string
	P        roadgraph.LonLat
	IngestTS string
}

type result struct {
	Checked, Over, InDistrict, InMargin int
	MaxM                                float64
	MaxID                               string
}

func main() {
	addr := flag.String("redis", os.Getenv("REDIS_ADDR"), "Redis address (default $REDIS_ADDR)")
	fleet := flag.String("fleet", "fleet-demo", "fleet id")
	district := flag.String("district", roadgraph.Default, fmt.Sprintf("district graph, one of %v", roadgraph.Districts()))
	maxM := flag.Float64("max-m", 1.0, "largest allowed distance from an edge, metres")
	sinceFlag := flag.String("since", "", "RFC3339 time; drivers last ingested before it are counted, not checked")
	flag.Parse()

	err := func() error {
		if *addr == "" {
			return errors.New("no Redis address: set -redis or REDIS_ADDR (compose: localhost:16379; kind: port-forward svc/redis first)")
		}
		var since time.Time
		if *sinceFlag != "" {
			var err error
			if since, err = time.Parse(time.RFC3339Nano, *sinceFlag); err != nil {
				return fmt.Errorf("-since: %w", err)
			}
		}
		return run(*addr, *fleet, *district, *maxM, since, os.Stdout)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "onroad: FAIL:", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, "onroad: OK")
}

// run checks every driver when since is zero; otherwise drivers whose ingest_ts
// is before since are left from an earlier run and only counted.
func run(addr, fleet, district string, maxM float64, since time.Time, out io.Writer) error {
	g, err := roadgraph.Load(district)
	if err != nil {
		return err
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	members, ps, err := read(ctx, rdb, fleet)
	if err != nil {
		return err
	}
	var current []driverPos
	var older, badTS int
	for _, d := range ps {
		if !since.IsZero() {
			ts, err := time.Parse(time.RFC3339Nano, d.IngestTS)
			if err != nil {
				badTS++
				continue
			}
			if ts.Before(since) {
				older++
				continue
			}
		}
		current = append(current, d)
	}
	r := check(g, current, maxM)
	fmt.Fprintf(out, "drivers in geo set   %d\n", members)
	fmt.Fprintf(out, "driver hashes found  %d\n", len(ps))
	fmt.Fprintf(out, "hashes missing       %d\n", members-len(ps))
	if !since.IsZero() {
		fmt.Fprintf(out, "older than -since, not checked  %d\n", older)
		fmt.Fprintf(out, "ingest_ts missing or unparseable  %d\n", badTS)
	}
	fmt.Fprintf(out, "checked              %d\n", r.Checked)
	fmt.Fprintf(out, "max distance m       %.3f (%s)\n", r.MaxM, r.MaxID)
	fmt.Fprintf(out, "over %.2f m          %d\n", maxM, r.Over)
	fmt.Fprintf(out, "in district          %d\n", r.InDistrict)
	fmt.Fprintf(out, "in margin            %d\n", r.InMargin)
	switch {
	case members > len(ps):
		return fmt.Errorf("%d of %d geo set members have no position in their hash", members-len(ps), members)
	case badTS > 0:
		return fmt.Errorf("%d drivers have no parseable ingest_ts to compare with -since", badTS)
	case r.Checked == 0:
		return errors.New("no driver positions checked")
	case r.Over > 0:
		return fmt.Errorf("%d of %d positions more than %.2f m from an edge", r.Over, r.Checked, maxM)
	}
	return nil
}

// read takes lat and lon from each driver's hash, not GEOPOS: the geo set stores
// positions quantised to about 0.6 m. Keys follow the location projector's layout.
// A member whose hash has no lat or lon is left out of the result.
func read(ctx context.Context, rdb redis.Cmdable, fleet string) (int, []driverPos, error) {
	ids, err := rdb.ZRange(ctx, "fleet:{"+fleet+"}:drivers:geo", 0, -1).Result()
	if err != nil {
		return 0, nil, fmt.Errorf("geo set: %w", err)
	}
	cmds := make([]*redis.SliceCmd, len(ids))
	pipe := rdb.Pipeline()
	for i, id := range ids {
		cmds[i] = pipe.HMGet(ctx, "fleet:{"+fleet+"}:driver:"+id, "lat", "lon", "ingest_ts")
	}
	if len(ids) > 0 {
		if _, err := pipe.Exec(ctx); err != nil {
			return 0, nil, fmt.Errorf("driver hashes: %w", err)
		}
	}
	var ps []driverPos
	for i, c := range cmds {
		v := c.Val()
		lat, okLat := v[0].(string)
		lon, okLon := v[1].(string)
		if !okLat || !okLon {
			continue
		}
		p, err := parse(lon, lat)
		if err != nil {
			return 0, nil, fmt.Errorf("driver %s: %w", ids[i], err)
		}
		ts, _ := v[2].(string)
		ps = append(ps, driverPos{ID: ids[i], P: p, IngestTS: ts})
	}
	return len(ids), ps, nil
}

func parse(lon, lat string) (roadgraph.LonLat, error) {
	x, err := strconv.ParseFloat(lon, 64)
	if err != nil {
		return roadgraph.LonLat{}, fmt.Errorf("lon %q: %w", lon, err)
	}
	y, err := strconv.ParseFloat(lat, 64)
	if err != nil {
		return roadgraph.LonLat{}, fmt.Errorf("lat %q: %w", lat, err)
	}
	return roadgraph.LonLat{Lon: x, Lat: y}, nil
}

func check(g *roadgraph.Graph, ps []driverPos, maxM float64) result {
	var r result
	for _, d := range ps {
		_, m := g.NearestEdgeM(d.P)
		r.Checked++
		if r.Checked == 1 || m > r.MaxM {
			r.MaxM, r.MaxID = m, d.ID
		}
		if m > maxM {
			r.Over++
		}
		if g.Source.District.Contains(d.P) {
			r.InDistrict++
		} else {
			r.InMargin++
		}
	}
	return r
}
