# Simulator
Device simulator and load profiles. Any city from an OpenStreetMap extract; adversarial by default (reorder, duplicates, reboot resets sequence, reconnect storms, clock skew). Lives here until its contract to the ingest gateway is stable, then moves to flotilla-sim.

## Running
`go run ./simulator [-drivers N] [-district maadi|downtown] [-seed S]`

- `-drivers` (default 1): drivers `D-0001`… (wider ids above 9,999), one report per second each.
- `-district` (default `maadi`): the road graph driven; an unknown name exits non-zero and lists the known ones.
- `-seed` (default 1): start points, destinations, waits and report phases. With the same seed a
  driver's n-th report (seq − first seq = n − 1) carries the same position; when reports go out in
  wall-clock time is not reproduced.

Each driver drives the fastest way (length ÷ road-class speed, table in `roadgraph/fastest.go`)
to a random node inside the district, waits 20–120 s, then picks the next. Environment:
`INGEST_URL`, `INGEST_TOKEN`, `FLEET_ID`, `OTEL_EXPORTER_OTLP_ENDPOINT`.

## Road data
The district graphs `roadgraph/maadi.json.gz` (the default) and `roadgraph/cairo-downtown.json.gz`
are derived from OpenStreetMap data, © OpenStreetMap contributors, available under the Open
Database License (ODbL) 1.0: https://www.openstreetmap.org/copyright.
`make roadgraph` builds each from its query in `cmd/roadgraph/<name>.overpassql`; each file
records that query, its SHA-256, the fetched bbox (the district plus a margin, so one-way
carriageways reconnect outside it), the district bbox drivers are sent to, where that bbox comes
from when OSM has no boundary for it, and the `osm_base` state of the data (the query's date pin).
