package roadgraph

import (
	"container/heap"
	"math"
)

// classSpeedKMH is the assumed driving speed per road class in urban Cairo: not
// measured, chosen to rank classes plausibly for routing and movement.
var classSpeedKMH = map[string]float64{
	"motorway":       70,
	"trunk":          60,
	"primary":        45,
	"secondary":      40,
	"tertiary":       35,
	"motorway_link":  40,
	"trunk_link":     35,
	"primary_link":   30,
	"secondary_link": 30,
	"tertiary_link":  25,
	"residential":    25,
	"unclassified":   25,
	"living_street":  10,
	"service":        15,
}

const defaultSpeedKMH = 25

// SpeedMPS is the driving speed on a road class, in metres per second.
func SpeedMPS(highway string) float64 {
	kmh, ok := classSpeedKMH[highway]
	if !ok {
		kmh = defaultSpeedKMH
	}
	return kmh / 3.6
}

// TravelS is the time to drive the edge at its class speed, in seconds.
func (e *Edge) TravelS() float64 {
	return e.LengthM / SpeedMPS(e.Highway)
}

// Fastest returns the edges to drive from node from to node to in the least
// travel time, in driving order; empty when from == to, false when to is
// unreachable. Equal travel times settle by node index, then by Out order, so
// the result is the same on every run over the same graph file.
func (g *Graph) Fastest(from, to int) ([]int, bool) {
	if from == to {
		return nil, true
	}
	dist := make([]float64, len(g.Nodes))
	via := make([]int32, len(g.Nodes))
	for i := range dist {
		dist[i] = math.Inf(1)
		via[i] = -1
	}
	dist[from] = 0
	q := &queue{{0, int32(from)}}
	for q.Len() > 0 {
		it := heap.Pop(q).(item)
		v := int(it.node)
		if it.s > dist[v] {
			continue
		}
		if v == to {
			break
		}
		for _, ei := range g.Out(v) {
			e := &g.Edges[ei]
			if s := it.s + e.TravelS(); s < dist[e.To] {
				dist[e.To] = s
				via[e.To] = ei
				heap.Push(q, item{s, int32(e.To)})
			}
		}
	}
	if via[to] < 0 {
		return nil, false
	}
	var drive []int
	for v := to; v != from; v = g.Edges[via[v]].From {
		drive = append(drive, int(via[v]))
	}
	for i, j := 0, len(drive)-1; i < j; i, j = i+1, j-1 {
		drive[i], drive[j] = drive[j], drive[i]
	}
	return drive, true
}

type item struct {
	s    float64
	node int32
}

type queue []item

func (q queue) Len() int { return len(q) }
func (q queue) Less(i, j int) bool {
	if q[i].s != q[j].s {
		return q[i].s < q[j].s
	}
	return q[i].node < q[j].node
}
func (q queue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *queue) Push(x any)   { *q = append(*q, x.(item)) }
func (q *queue) Pop() any {
	old := *q
	it := old[len(old)-1]
	*q = old[:len(old)-1]
	return it
}

// DistanceToLineM is the distance in metres from p to the nearest point of the
// polyline, on an equirectangular projection about p (local metres, longitude
// scaled by cos(lat) at p).
func DistanceToLineM(p LonLat, line []LonLat) float64 {
	const mPerDeg = 6371008.8 * math.Pi / 180
	kx := math.Cos(p.Lat*math.Pi/180) * mPerDeg
	xy := func(q LonLat) (float64, float64) { return (q.Lon - p.Lon) * kx, (q.Lat - p.Lat) * mPerDeg }
	best := math.Inf(1)
	ax, ay := xy(line[0])
	if len(line) == 1 {
		return math.Hypot(ax, ay)
	}
	for _, q := range line[1:] {
		bx, by := xy(q)
		dx, dy := bx-ax, by-ay
		t := 0.0
		if l2 := dx*dx + dy*dy; l2 > 0 {
			t = min(1, max(0, -(ax*dx+ay*dy)/l2))
		}
		best = min(best, math.Hypot(ax+t*dx, ay+t*dy))
		ax, ay = bx, by
	}
	return best
}
