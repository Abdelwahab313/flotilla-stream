// Package fleet moves simulated drivers over a district's road graph,
// one second per step, with no clock: the caller decides when a step happens.
package fleet

import (
	"fmt"
	"math/rand/v2"
	"strconv"

	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

const (
	minDwellS = 20
	maxDwellS = 120
)

// Driver drives from district node to district node by the fastest way and
// waits 20–120 s at each destination.
type Driver struct {
	ID string

	g        *roadgraph.Graph
	district []int
	rng      *rand.Rand

	at    int   // node the driver is at, or last left
	legs  []int // edge indices; legs[leg] is the edge being driven
	leg   int
	along float64 // metres driven along legs[leg]
	dwell int     // seconds still to stand at a destination
	pos   roadgraph.LonLat
}

// New places n drivers, D-0001 onwards, on random district nodes. Each driver
// draws from its own generator seeded by (seed, index), so a driver's movement
// is the same however the drivers are scheduled.
func New(g *roadgraph.Graph, n int, seed uint64) ([]*Driver, error) {
	var district []int
	for v := range g.Nodes {
		if g.InDistrict(v) {
			district = append(district, v)
		}
	}
	if len(district) < 2 {
		return nil, fmt.Errorf("fleet: %d graph nodes in the district, need 2", len(district))
	}
	width := max(4, len(strconv.Itoa(n)))
	ds := make([]*Driver, n)
	for i := range ds {
		d := &Driver{
			ID:       fmt.Sprintf("D-%0*d", width, i+1),
			g:        g,
			district: district,
			rng:      rand.New(rand.NewPCG(seed, uint64(i))),
		}
		d.at = district[d.rng.IntN(len(district))]
		d.pos = g.Nodes[d.at]
		d.plan()
		ds[i] = d
	}
	return ds, nil
}

func (d *Driver) plan() {
	to := d.at
	for to == d.at {
		to = d.district[d.rng.IntN(len(d.district))]
	}
	legs, ok := d.g.Fastest(d.at, to)
	if !ok {
		panic(fmt.Sprintf("fleet: node %d unreachable from %d; the graph is not strongly connected", to, d.at))
	}
	d.legs, d.leg, d.along = legs, 0, 0
}

// Step advances the driver by one second and returns where it then is.
func (d *Driver) Step() roadgraph.LonLat {
	if d.dwell > 0 {
		d.dwell--
		if d.dwell == 0 {
			d.plan()
		}
		return d.pos
	}
	left := 1.0
	for {
		e := &d.g.Edges[d.legs[d.leg]]
		v := roadgraph.SpeedMPS(e.Highway)
		rest := e.LengthM - d.along
		if rest > v*left {
			d.along += v * left
			d.pos = pointAlong(e.Geom, d.along)
			return d.pos
		}
		left -= rest / v
		d.leg, d.along, d.at = d.leg+1, 0, e.To
		if d.leg == len(d.legs) {
			d.dwell = minDwellS + d.rng.IntN(maxDwellS-minDwellS+1)
			d.pos = d.g.Nodes[d.at]
			return d.pos
		}
	}
}

// pointAlong is the point m metres along the polyline, measured by the haversine
// length of its pieces, as the edge lengths are.
func pointAlong(geom []roadgraph.LonLat, m float64) roadgraph.LonLat {
	for i := 1; i < len(geom); i++ {
		a, b := geom[i-1], geom[i]
		piece := roadgraph.DistanceM(a, b)
		if m < piece {
			f := m / piece
			return roadgraph.LonLat{Lon: a.Lon + f*(b.Lon-a.Lon), Lat: a.Lat + f*(b.Lat-a.Lat)}
		}
		m -= piece
	}
	return geom[len(geom)-1]
}
