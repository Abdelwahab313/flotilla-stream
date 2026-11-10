package roadgraph

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestNearestEdgeMatchesFullScan(t *testing.T) {
	g, err := Load(Default)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(4, 5))
	b := g.Source.BBox
	var near int
	for i := range 300 {
		var p LonLat
		if i%3 == 0 {
			p = LonLat{Lon: b.W + rng.Float64()*(b.E-b.W), Lat: b.S + rng.Float64()*(b.N-b.S)}
		} else {
			// Within about 15 m of a shape point, so both the grid and the fallback are exercised.
			e := g.Edges[rng.IntN(len(g.Edges))]
			q := e.Geom[rng.IntN(len(e.Geom))]
			p = LonLat{Lon: q.Lon + (rng.Float64()-0.5)*0.0003, Lat: q.Lat + (rng.Float64()-0.5)*0.0003}
		}
		want := math.Inf(1)
		for _, e := range g.Edges {
			want = min(want, DistanceToLineM(p, e.Geom))
		}
		edge, got := g.NearestEdgeM(p)
		if got != want || DistanceToLineM(p, g.Edges[edge].Geom) != got {
			t.Fatalf("%v: NearestEdgeM = edge %d at %.4f m, full scan %.4f m", p, edge, got, want)
		}
		if got <= gridPadM {
			near++
		}
	}
	if near == 0 || near == 300 {
		t.Fatalf("%d of 300 points within %d m: want both grid hits and fallbacks", near, gridPadM)
	}
}

func TestNearestEdgeNoEdges(t *testing.T) {
	g := handGraph(1)
	if edge, m := g.NearestEdgeM(LonLat{}); edge != -1 || !math.IsInf(m, 1) {
		t.Fatalf("got %d, %v", edge, m)
	}
}
