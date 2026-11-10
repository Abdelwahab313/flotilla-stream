package fleet

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"sync"
	"testing"

	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

func maadi(t *testing.T) *roadgraph.Graph {
	t.Helper()
	g, err := roadgraph.Load("maadi")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// run steps every driver of a fresh fleet, each in its own goroutine when
// concurrent, and returns the points per driver.
func run(t *testing.T, g *roadgraph.Graph, n, steps int, seed uint64, concurrent bool) [][]roadgraph.LonLat {
	t.Helper()
	ds, err := New(g, n, seed)
	if err != nil {
		t.Fatal(err)
	}
	pts := make([][]roadgraph.LonLat, n)
	var wg sync.WaitGroup
	for i, d := range ds {
		drive := func() {
			for range steps {
				pts[i] = append(pts[i], d.Step())
			}
		}
		if concurrent {
			wg.Go(drive)
		} else {
			drive()
		}
	}
	wg.Wait()
	return pts
}

func hash(pts [][]roadgraph.LonLat) [32]byte {
	h := sha256.New()
	var b [16]byte
	for _, ps := range pts {
		for _, p := range ps {
			binary.LittleEndian.PutUint64(b[:8], math.Float64bits(p.Lon))
			binary.LittleEndian.PutUint64(b[8:], math.Float64bits(p.Lat))
			h.Write(b[:])
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// The check is independent of the drivers' own idea of their edge: every point is
// tested against all edges of the graph, prefiltered by a grid of edge bounding boxes.
func TestDriversStayOnRoad(t *testing.T) {
	g := maadi(t)
	const cellDeg, padDeg = 0.002, 0.00005 // 0.00005° is at least 4.8 m at this latitude
	type cell struct{ x, y int }
	at := func(lon, lat float64) cell { return cell{int(math.Floor(lon / cellDeg)), int(math.Floor(lat / cellDeg))} }
	grid := map[cell][]int{}
	for i, e := range g.Edges {
		w, s, east, n := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, p := range e.Geom {
			w, s, east, n = min(w, p.Lon), min(s, p.Lat), max(east, p.Lon), max(n, p.Lat)
		}
		lo, hi := at(w-padDeg, s-padDeg), at(east+padDeg, n+padDeg)
		for x := lo.x; x <= hi.x; x++ {
			for y := lo.y; y <= hi.y; y++ {
				grid[cell{x, y}] = append(grid[cell{x, y}], i)
			}
		}
	}

	maxSpeed := 0.0
	for _, e := range g.Edges {
		maxSpeed = max(maxSpeed, roadgraph.SpeedMPS(e.Highway))
	}
	pts := run(t, g, 50, 600, 1, false)
	var points, waiting int
	for i, ps := range pts {
		for j, p := range ps {
			points++
			best := math.Inf(1)
			for _, ei := range grid[at(p.Lon, p.Lat)] {
				best = min(best, roadgraph.DistanceToLineM(p, g.Edges[ei].Geom))
				if best <= 1 {
					break
				}
			}
			if best > 1 {
				t.Fatalf("driver %d step %d: %v is %.2f m from the nearest edge", i, j, p, best)
			}
			if j > 0 {
				if m := roadgraph.DistanceM(ps[j-1], p); m > maxSpeed+0.01 {
					t.Fatalf("driver %d step %d: moved %.4f m in one second, fastest class is %.4f m/s", i, j, m, maxSpeed)
				} else if m == 0 {
					waiting++
				}
			}
		}
	}
	if waiting == 0 || waiting == points-len(pts) {
		t.Fatalf("%d of %d steps waiting: want both moving and waiting drivers", waiting, points)
	}
	t.Logf("%d points within 1 m of an edge, %d waiting steps", points, waiting)
}

func TestDestinationsAreInTheDistrict(t *testing.T) {
	g := maadi(t)
	ds, err := New(g, 20, 3)
	if err != nil {
		t.Fatal(err)
	}
	var arrivals int
	for _, d := range ds {
		if !g.InDistrict(d.at) {
			t.Fatalf("%s starts at node %d outside the district", d.ID, d.at)
		}
		for range 900 {
			moving := d.dwell == 0
			d.Step()
			if moving && d.dwell > 0 {
				arrivals++
				if !g.InDistrict(d.at) || d.dwell < minDwellS || d.dwell > maxDwellS {
					t.Fatalf("%s waits at node %d (in district %v) for %d s", d.ID, d.at, g.InDistrict(d.at), d.dwell)
				}
			}
		}
	}
	if arrivals == 0 {
		t.Fatal("no driver arrived anywhere in 900 steps")
	}
}

func TestSameSeedSameMovement(t *testing.T) {
	g := maadi(t)
	a := hash(run(t, g, 20, 300, 1, false))
	b := hash(run(t, g, 20, 300, 1, true))
	if a != b {
		t.Fatalf("seed 1: sequential %x, concurrent %x", a, b)
	}
	if c := hash(run(t, g, 20, 300, 2, false)); c == a {
		t.Fatalf("seeds 1 and 2 both hash to %x", a)
	}
}

// decode builds a hand-made graph through roadgraph.Decode; the whole fetched
// bbox is the district.
func decode(t *testing.T, nodes []float64, segs ...roadgraph.Segment) *roadgraph.Graph {
	t.Helper()
	bbox := roadgraph.BBox{S: 29.96, W: 31.24, N: 29.98, E: 31.26}
	f := roadgraph.File{
		Format:   roadgraph.FormatVersion,
		Source:   roadgraph.Source{BBox: bbox, District: bbox},
		Nodes:    nodes,
		Segments: segs,
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(f); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	g, err := roadgraph.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func lengthM(pts ...float64) float64 {
	var m float64
	for i := 2; i < len(pts); i += 2 {
		m += roadgraph.DistanceM(roadgraph.LonLat{Lon: pts[i-2], Lat: pts[i-1]}, roadgraph.LonLat{Lon: pts[i], Lat: pts[i+1]})
	}
	return m
}

// line is one two-way residential street of about 100 m.
func line(t *testing.T) *roadgraph.Graph {
	return decode(t, []float64{31.25, 29.97, 31.251, 29.97},
		roadgraph.Segment{A: 0, B: 1, Way: 1, Highway: "residential", LengthM: lengthM(31.25, 29.97, 31.251, 29.97)})
}

// Nodes 1 and 2 share a point (a zero-length edge between them), and the street
// from 0 to 1 repeats a shape point.
func TestStepOverDegenerateGeometry(t *testing.T) {
	g := decode(t, []float64{31.25, 29.97, 31.251, 29.97, 31.251, 29.97, 31.252, 29.971},
		roadgraph.Segment{A: 0, B: 1, Way: 1, Highway: "residential", Shape: []float64{31.2505, 29.9701, 31.2505, 29.9701},
			LengthM: lengthM(31.25, 29.97, 31.2505, 29.9701, 31.2505, 29.9701, 31.251, 29.97)},
		roadgraph.Segment{A: 1, B: 2, Way: 2, Highway: "service", LengthM: 0},
		roadgraph.Segment{A: 2, B: 3, Way: 3, Highway: "primary", LengthM: lengthM(31.251, 29.97, 31.252, 29.971)},
	)
	ds, err := New(g, 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	reached := map[int]bool{}
	for _, d := range ds {
		for k := range 2000 {
			moving := d.dwell == 0
			dest := g.Edges[d.legs[len(d.legs)-1]].To
			p := d.Step()
			if math.IsNaN(p.Lon) || math.IsNaN(p.Lat) {
				t.Fatalf("%s step %d: NaN position", d.ID, k)
			}
			best := math.Inf(1)
			for _, e := range g.Edges {
				best = min(best, roadgraph.DistanceToLineM(p, e.Geom))
			}
			if best > 1 {
				t.Fatalf("%s step %d: %v is %.2f m from the nearest edge", d.ID, k, p, best)
			}
			if moving && d.dwell > 0 {
				if d.at != dest || p != g.Nodes[dest] {
					t.Fatalf("%s step %d: arrived at node %d %v, was driving to %d", d.ID, k, d.at, p, dest)
				}
				reached[dest] = true
			}
		}
	}
	if len(reached) != len(g.Nodes) {
		t.Fatalf("destinations reached %v, want all %d nodes", reached, len(g.Nodes))
	}
}

func TestStepDrivesAtClassSpeedThenDwells(t *testing.T) {
	g := line(t)
	ds, err := New(g, 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	d := ds[0]
	start := d.pos
	v := roadgraph.SpeedMPS("residential")
	length := g.Edges[0].LengthM
	for k := 1; float64(k)*v < length; k++ {
		if got := roadgraph.DistanceM(start, d.Step()); math.Abs(got-float64(k)*v) > 0.01 {
			t.Fatalf("step %d: %.3f m from start, want %.3f", k, got, float64(k)*v)
		}
	}
	end := d.Step()
	if math.Abs(roadgraph.DistanceM(start, end)-length) > 0.01 || d.dwell < minDwellS || d.dwell > maxDwellS {
		t.Fatalf("arrival: %v, dwell %d", end, d.dwell)
	}
	for range d.dwell {
		if p := d.Step(); p != end {
			t.Fatalf("moved to %v while dwelling", p)
		}
	}
	if p := d.Step(); roadgraph.DistanceM(end, p) == 0 {
		t.Fatal("did not leave after the dwell")
	}
}

func TestDriverIDs(t *testing.T) {
	g := line(t)
	for _, tt := range []struct {
		n           int
		first, last string
	}{
		{1, "D-0001", "D-0001"},
		{9999, "D-0001", "D-9999"},
		{10000, "D-00001", "D-10000"},
	} {
		ds, err := New(g, tt.n, 1)
		if err != nil {
			t.Fatal(err)
		}
		if ds[0].ID != tt.first || ds[len(ds)-1].ID != tt.last {
			t.Errorf("n=%d: ids %s..%s, want %s..%s", tt.n, ds[0].ID, ds[len(ds)-1].ID, tt.first, tt.last)
		}
	}
}
