package roadgraph

import "math"

const (
	gridCellDeg = 0.002
	gridPadM    = 10
)

type gridCell struct{ x, y int }

func cellOf(lon, lat float64) gridCell {
	return gridCell{int(math.Floor(lon / gridCellDeg)), int(math.Floor(lat / gridCellDeg))}
}

// indexGrid files every edge under each grid cell its bounding box, grown by
// gridPadM metres, overlaps: any edge within gridPadM of a point is then filed
// under the point's cell.
func (g *Graph) indexGrid() {
	const mPerDeg = 6371008.8 * math.Pi / 180
	maxLat := 0.0
	for _, p := range g.Nodes {
		maxLat = max(maxLat, math.Abs(p.Lat))
	}
	padLat := gridPadM / mPerDeg
	padLon := gridPadM / (mPerDeg * math.Cos((maxLat+1)*math.Pi/180))
	g.grid = map[gridCell][]int32{}
	for i, e := range g.Edges {
		w, s, east, n := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, p := range e.Geom {
			w, s, east, n = min(w, p.Lon), min(s, p.Lat), max(east, p.Lon), max(n, p.Lat)
		}
		lo, hi := cellOf(w-padLon, s-padLat), cellOf(east+padLon, n+padLat)
		for x := lo.x; x <= hi.x; x++ {
			for y := lo.y; y <= hi.y; y++ {
				g.grid[gridCell{x, y}] = append(g.grid[gridCell{x, y}], int32(i))
			}
		}
	}
}

// NearestEdgeM returns the edge whose geometry lies nearest to p and that
// distance in metres (DistanceToLineM); -1 and +Inf for a graph with no edges.
// The first call builds a grid index; it is safe for concurrent use.
func (g *Graph) NearestEdgeM(p LonLat) (int, float64) {
	g.gridOnce.Do(g.indexGrid)
	edge, best := -1, math.Inf(1)
	for _, ei := range g.grid[cellOf(p.Lon, p.Lat)] {
		if m := DistanceToLineM(p, g.Edges[ei].Geom); m < best {
			edge, best = int(ei), m
		}
	}
	if best <= gridPadM {
		return edge, best
	}
	for i := range g.Edges {
		if m := DistanceToLineM(p, g.Edges[i].Geom); m < best {
			edge, best = i, m
		}
	}
	return edge, best
}
