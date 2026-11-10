package roadgraph

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func handGraph(nodes int, edges ...Edge) *Graph {
	g := &Graph{Nodes: make([]LonLat, nodes), Edges: edges}
	g.indexOut()
	return g
}

func driveNodes(g *Graph, from int, drive []int) []int {
	ns := []int{from}
	for _, ei := range drive {
		ns = append(ns, g.Edges[ei].To)
	}
	return ns
}

func TestFastestPrefersFasterRoadOverShorter(t *testing.T) {
	g := handGraph(3,
		Edge{From: 0, To: 1, Highway: "residential", LengthM: 1000},
		Edge{From: 0, To: 2, Highway: "primary", LengthM: 600},
		Edge{From: 2, To: 1, Highway: "primary", LengthM: 600},
	)
	if g.Edges[0].TravelS() <= g.Edges[1].TravelS()+g.Edges[2].TravelS() {
		t.Fatal("fixture: the direct residential road must be the slower one")
	}
	drive, ok := g.Fastest(0, 1)
	if !ok || !slices.Equal(drive, []int{1, 2}) {
		t.Fatalf("Fastest(0, 1) = %v, %v; want [1 2] (via the primary road)", drive, ok)
	}
}

func TestFastestTiesSettleByNodeIndex(t *testing.T) {
	edges := []Edge{
		{From: 0, To: 2, Highway: "residential", LengthM: 100},
		{From: 0, To: 1, Highway: "residential", LengthM: 100},
		{From: 2, To: 3, Highway: "residential", LengthM: 100},
		{From: 1, To: 3, Highway: "residential", LengthM: 100},
	}
	reversed := slices.Clone(edges)
	slices.Reverse(reversed)
	for _, order := range [][]Edge{edges, reversed} {
		g := handGraph(4, slices.Clone(order)...)
		for range 3 {
			drive, ok := g.Fastest(0, 3)
			if got := driveNodes(g, 0, drive); !ok || !slices.Equal(got, []int{0, 1, 3}) {
				t.Fatalf("edge order %v: drive through nodes %v, want [0 1 3]", order, got)
			}
		}
	}
}

func TestFastestSameNodeAndUnreachable(t *testing.T) {
	g := handGraph(2, Edge{From: 0, To: 1, Oneway: true, Highway: "residential", LengthM: 10})
	if drive, ok := g.Fastest(1, 1); !ok || len(drive) != 0 {
		t.Fatalf("Fastest(1, 1) = %v, %v", drive, ok)
	}
	if drive, ok := g.Fastest(1, 0); ok {
		t.Fatalf("Fastest(1, 0) against a one-way = %v, want unreachable", drive)
	}
}

func TestOutListsEachNodesEdgesInOrder(t *testing.T) {
	forEachDistrict(t, func(t *testing.T, _ string, g *Graph) {
		want := make([][]int32, len(g.Nodes))
		for i, e := range g.Edges {
			want[e.From] = append(want[e.From], int32(i))
		}
		for v := range g.Nodes {
			if !slices.Equal(g.Out(v), want[v]) {
				t.Fatalf("Out(%d) = %v, want %v", v, g.Out(v), want[v])
			}
		}
	})
}

// The raw File's segments are the independent source here: a traversal u→v of
// way w is allowed only if some segment of w runs u→v, or is two-way between them.
func TestFastestNeverDrivesAgainstOneway(t *testing.T) {
	g, err := Load(Default)
	if err != nil {
		t.Fatal(err)
	}
	fh, err := embedded.Open(files[Default])
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	zr, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	var f File
	if err := json.NewDecoder(zr).Decode(&f); err != nil {
		t.Fatal(err)
	}
	type dir struct {
		u, v int32
		way  int64
	}
	allowed, oneway := map[dir]bool{}, map[dir]bool{}
	for _, s := range f.Segments {
		allowed[dir{s.A, s.B, s.Way}] = true
		if s.Oneway {
			oneway[dir{s.A, s.B, s.Way}] = true
		} else {
			allowed[dir{s.B, s.A, s.Way}] = true
		}
	}

	var district []int
	for v := range g.Nodes {
		if g.InDistrict(v) {
			district = append(district, v)
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	var traversals, onOneway int
	for range 200 {
		from, to := district[rng.IntN(len(district))], district[rng.IntN(len(district))]
		drive, ok := g.Fastest(from, to)
		if !ok {
			t.Fatalf("%d -> %d unreachable", from, to)
		}
		at := from
		for _, ei := range drive {
			e := g.Edges[ei]
			if e.From != at {
				t.Fatalf("drive %d -> %d: edge %d starts at %d, previous ended at %d", from, to, ei, e.From, at)
			}
			d := dir{int32(e.From), int32(e.To), e.Way}
			if !allowed[d] {
				t.Fatalf("drive %d -> %d: way %d driven %d -> %d, no raw segment allows it (one-way the other way: %v)",
					from, to, e.Way, e.From, e.To, oneway[dir{d.v, d.u, d.way}])
			}
			if oneway[d] {
				onOneway++
			}
			traversals++
			at = e.To
		}
		if at != to {
			t.Fatalf("drive %d -> %d ends at %d", from, to, at)
		}
	}
	if onOneway == 0 {
		t.Fatalf("%d traversals sampled, none on a one-way segment: the check exercised nothing", traversals)
	}
	t.Logf("%d traversals, %d on one-way segments", traversals, onOneway)
}

func TestDistanceToLineM(t *testing.T) {
	const mPerDegLat = 6371008.8 * math.Pi / 180
	line := []LonLat{{Lon: 31.25, Lat: 29.97}, {Lon: 31.26, Lat: 29.97}}
	tests := []struct {
		name string
		p    LonLat
		want float64
	}{
		{"10 m north of the middle", LonLat{Lon: 31.255, Lat: 29.97 + 10/mPerDegLat}, 10},
		{"on the line", LonLat{Lon: 31.2571, Lat: 29.97}, 0},
		{"10 m south of an end", LonLat{Lon: 31.25, Lat: 29.97 - 10/mPerDegLat}, 10},
		{"beyond the end", LonLat{Lon: 31.26 + 10/(mPerDegLat*math.Cos(29.97*math.Pi/180)), Lat: 29.97}, 10},
	}
	for _, tt := range tests {
		if got := DistanceToLineM(tt.p, line); math.Abs(got-tt.want) > 0.01 {
			t.Errorf("%s: %.4f m, want %.2f", tt.name, got, tt.want)
		}
	}
	if got := DistanceToLineM(line[0], line[:1]); got != 0 {
		t.Errorf("single point: %v", got)
	}
}
