package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

const runMainEnv = "ONROAD_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// project writes what the location projector writes; hash false leaves only the
// geo member, and an empty ingestTS leaves that field out.
func project(t *testing.T, rdb *redis.Client, id string, p roadgraph.LonLat, hash bool, ingestTS string) {
	t.Helper()
	ctx := context.Background()
	if err := rdb.GeoAdd(ctx, "fleet:{f}:drivers:geo", &redis.GeoLocation{Name: id, Longitude: p.Lon, Latitude: p.Lat}).Err(); err != nil {
		t.Fatal(err)
	}
	if !hash {
		return
	}
	fields := []any{"seq", 1, "lat", strconv.FormatFloat(p.Lat, 'f', -1, 64), "lon", strconv.FormatFloat(p.Lon, 'f', -1, 64)}
	if ingestTS != "" {
		fields = append(fields, "ingest_ts", ingestTS)
	}
	if err := rdb.HSet(ctx, "fleet:{f}:driver:"+id, fields...).Err(); err != nil {
		t.Fatal(err)
	}
}

func wantLines(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("output lacks %q:\n%s", l, out)
		}
	}
}

func TestRun(t *testing.T) {
	g, err := roadgraph.Load(roadgraph.Default)
	if err != nil {
		t.Fatal(err)
	}
	inside, margin := -1, -1
	for v := range g.Nodes {
		if g.InDistrict(v) && inside < 0 {
			inside = v
		}
		if !g.InDistrict(v) && margin < 0 {
			margin = v
		}
	}
	var off roadgraph.LonLat
	for v := range g.Nodes {
		if !g.InDistrict(v) {
			continue
		}
		off = roadgraph.LonLat{Lon: g.Nodes[v].Lon + 0.0003, Lat: g.Nodes[v].Lat + 0.0003}
		if _, m := g.NearestEdgeM(off); m > 5 {
			break
		}
	}
	const before, since, after = "2026-11-10T09:59:59.5Z", "2026-11-10T10:00:00Z", "2026-11-10T10:00:00.25Z"
	sinceT, _ := time.Parse(time.RFC3339, since)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	var out bytes.Buffer
	runOut := func(fleet string, since time.Time) error {
		out.Reset()
		return run(mr.Addr(), fleet, roadgraph.Default, 1, since, &out)
	}

	project(t, rdb, "D-0001", g.Nodes[inside], true, after)
	project(t, rdb, "D-0002", g.Nodes[margin], true, after)
	if err := runOut("f", time.Time{}); err != nil {
		t.Fatalf("on-road positions: %v\n%s", err, out.String())
	}
	wantLines(t, out.String(), "drivers in geo set   2", "hashes missing       0", "checked              2",
		"max distance m       0.000", "over 1.00 m          0", "in district          1", "in margin            1")

	project(t, rdb, "D-0003", g.Nodes[inside], false, "")
	if err := runOut("f", time.Time{}); err == nil || !strings.Contains(err.Error(), "no position in their hash") {
		t.Fatalf("geo member without hash: %v\n%s", err, out.String())
	}
	wantLines(t, out.String(), "hashes missing       1")
	project(t, rdb, "D-0003", g.Nodes[inside], true, after)

	project(t, rdb, "D-0004", off, true, before)
	if err := runOut("f", time.Time{}); err == nil || !strings.Contains(out.String(), "(D-0004)") {
		t.Fatalf("off-road position without -since: %v\n%s", err, out.String())
	}
	wantLines(t, out.String(), "over 1.00 m          1")
	if err := runOut("f", sinceT); err != nil {
		t.Fatalf("off-road position older than -since: %v\n%s", err, out.String())
	}
	wantLines(t, out.String(), "older than -since, not checked  1", "ingest_ts missing or unparseable  0", "checked              3")

	project(t, rdb, "D-0005", g.Nodes[inside], true, "")
	if err := runOut("f", sinceT); err == nil || !strings.Contains(err.Error(), "ingest_ts") {
		t.Fatalf("missing ingest_ts with -since: %v\n%s", err, out.String())
	}
	mr.HSet("fleet:{f}:driver:D-0005", "ingest_ts", "yesterday")
	if err := runOut("f", sinceT); err == nil || !strings.Contains(err.Error(), "ingest_ts") {
		t.Fatalf("unparseable ingest_ts with -since: %v\n%s", err, out.String())
	}
	mr.HSet("fleet:{f}:driver:D-0005", "ingest_ts", after)
	if err := runOut("f", sinceT); err != nil {
		t.Fatalf("after fixing D-0005: %v\n%s", err, out.String())
	}

	if err := runOut("empty", time.Time{}); err == nil {
		t.Fatalf("no positions passed:\n%s", out.String())
	}

	mr.HSet("fleet:{f}:driver:D-0003", "lat", "x")
	if err := runOut("f", time.Time{}); err == nil || !strings.Contains(err.Error(), "D-0003") {
		t.Fatalf("malformed lat: %v", err)
	}
}

func TestNoRedisAddressFails(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "REDIS_ADDR=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() == 0 || !strings.Contains(stderr.String(), "set -redis or REDIS_ADDR") {
		t.Fatalf("exit: %v; stderr:\n%s", err, stderr.String())
	}
}
