package projector

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Abdelwahab313/flotilla-stream/internal/position"
)

func TestApplyMiniredis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	testNewestWins(t, rdb, "test-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	testRefusedPointWritesNothing(t, rdb, "test-"+strconv.FormatInt(time.Now().UnixNano(), 36))
}

func report(fleet string, seq int64) position.Reported {
	return position.Reported{
		EventID:    "e" + strconv.FormatInt(seq, 10),
		FleetID:    fleet,
		DriverID:   "D-1",
		Seq:        seq,
		DeviceTime: time.Date(2026, 11, 4, 12, 0, int(seq), 0, time.UTC),
		IngestTime: time.Date(2026, 11, 4, 12, 0, int(seq), 0, time.UTC),
		Lat:        30 + float64(seq)/1000,
		Lon:        31 + float64(seq)/1000,
	}
}

// oneByOne applies records as one-record chunks of a partition of its own, so
// the shared tests can run against a real Redis without touching another
// partition's owner or offset.
type oneByOne struct {
	s     Store
	p     int32
	topic string
	last  int64
}

func newOneByOne(t *testing.T, rdb *redis.Client) *oneByOne {
	t.Helper()
	ctx := context.Background()
	o := &oneByOne{s: Store{RDB: rdb}, p: int32(1_000_000 + time.Now().UnixNano()%1_000_000), last: -1}
	field := strconv.Itoa(int(o.p))
	// Reuse a stored topic so a claim never discards a running projector's state.
	o.topic = rdb.Get(ctx, TopicKey).Val()
	if o.topic == "" {
		o.topic = "test-topic"
		t.Cleanup(func() { rdb.Del(context.Background(), TopicKey) })
	}
	t.Cleanup(func() {
		rdb.HDel(context.Background(), OwnerKey, field)
		rdb.HDel(context.Background(), OffsetsKey, field)
	})
	if _, _, err := o.s.Claim(ctx, 1, o.topic, true, []int32{o.p}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	return o
}

func (o *oneByOne) apply(ctx context.Context, r position.Reported, tc map[string]string, publish bool) (bool, error) {
	res, err := o.s.ApplyChunk(ctx, o.p, 1, o.topic, o.last, o.last+1, []Update{{R: r, Trace: tc, Publish: publish}})
	if err != nil {
		return false, err
	}
	if res.Outcome != Applied {
		return false, &unexpectedOutcome{res}
	}
	o.last++
	return res.Accepted[0], nil
}

type unexpectedOutcome struct{ res ChunkResult }

func (u *unexpectedOutcome) Error() string {
	return "unexpected outcome " + strconv.Itoa(int(u.res.Outcome))
}

// testNewestWins runs against any Redis: miniredis in unit tests, the compose
// Redis under the integration tag.
func testNewestWins(t *testing.T, rdb *redis.Client, fleet string) {
	ctx := context.Background()
	o := newOneByOne(t, rdb)
	t.Cleanup(func() { rdb.Del(context.Background(), DriverKey(fleet, "D-1"), GeoKey(fleet)) })

	sub := rdb.Subscribe(ctx, position.UpdatesChannel(fleet))
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	updates := sub.Channel()

	steps := []struct {
		name     string
		seq      int64
		silent   bool
		accepted bool
		wantSeq  int64
	}{
		{"first", 5, false, true, 5},
		{"newer", 6, false, true, 6},
		{"duplicate", 6, false, false, 6},
		{"older after newer", 4, false, false, 6},
		{"redelivered batch: 5", 5, false, false, 6},
		{"redelivered batch: 6", 6, false, false, 6},
		{"skip ahead", 9, false, true, 9},
		{"late arrival in the gap", 8, false, false, 9},
		{"replayed newer: written, not published", 10, true, true, 10},
		{"replayed older", 7, true, false, 10},
		{"live after replay", 11, false, true, 11},
	}
	var published []int64
	for _, st := range steps {
		accepted, err := o.apply(ctx, report(fleet, st.seq), map[string]string{"traceparent": "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"}, !st.silent)
		if err != nil {
			t.Fatalf("%s: apply: %v", st.name, err)
		}
		if accepted != st.accepted {
			t.Errorf("%s: accepted = %v, want %v", st.name, accepted, st.accepted)
		}
		if accepted && !st.silent {
			published = append(published, st.seq)
		}
		h, err := rdb.HGetAll(ctx, DriverKey(fleet, "D-1")).Result()
		if err != nil {
			t.Fatalf("%s: hgetall: %v", st.name, err)
		}
		want := report(fleet, st.wantSeq)
		if h["seq"] != strconv.FormatInt(want.Seq, 10) || h["event_id"] != want.EventID ||
			h["lat"] != strconv.FormatFloat(want.Lat, 'f', -1, 64) || h["lon"] != strconv.FormatFloat(want.Lon, 'f', -1, 64) {
			t.Errorf("%s: stored %v, want seq %d", st.name, h, want.Seq)
		}
		pos, err := rdb.GeoPos(ctx, GeoKey(fleet), "D-1").Result()
		if err != nil || len(pos) != 1 || pos[0] == nil {
			t.Fatalf("%s: geopos: %v %v", st.name, pos, err)
		}
		if d := pos[0].Latitude - want.Lat; d > 1e-5 || d < -1e-5 {
			t.Errorf("%s: geo lat %v, want %v", st.name, pos[0].Latitude, want.Lat)
		}
	}

	for _, wantSeq := range published {
		select {
		case m := <-updates:
			var u position.Update
			if err := json.Unmarshal([]byte(m.Payload), &u); err != nil {
				t.Fatalf("decode update: %v", err)
			}
			if u.Seq != wantSeq || u.DriverID != "D-1" || u.Trace["traceparent"] == "" {
				t.Errorf("update = %+v, want seq %d with trace", u, wantSeq)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing update for seq %d", wantSeq)
		}
	}
	select {
	case m := <-updates:
		t.Errorf("unexpected extra update %s", m.Payload)
	case <-time.After(100 * time.Millisecond):
	}
}

func testRefusedPointWritesNothing(t *testing.T, rdb *redis.Client, fleet string) {
	ctx := context.Background()
	o := newOneByOne(t, rdb)
	t.Cleanup(func() { rdb.Del(context.Background(), DriverKey(fleet, "D-1"), GeoKey(fleet)) })

	if _, err := o.apply(ctx, report(fleet, 1), nil, true); err != nil {
		t.Fatalf("apply seq 1: %v", err)
	}
	r := report(fleet, 2)
	r.Lat = 86
	if _, err := o.apply(ctx, r, nil, true); err == nil {
		t.Fatal("apply at lat 86: want the geo index to refuse it")
	}
	if seq := rdb.HGet(ctx, DriverKey(fleet, "D-1"), "seq").Val(); seq != "1" {
		t.Errorf("hash seq = %q after a refused point, want 1", seq)
	}
	if off := rdb.HGet(ctx, OffsetsKey, strconv.Itoa(int(o.p))).Val(); off != "0" {
		t.Errorf("offset = %q after a refused point, want 0", off)
	}
	pos := rdb.GeoPos(ctx, GeoKey(fleet), "D-1").Val()
	if len(pos) != 1 || pos[0] == nil || pos[0].Latitude > 31 {
		t.Errorf("geo point = %+v after a refused point, want seq 1's", pos)
	}
}

func miniStore(t *testing.T) (*miniredis.Miniredis, *redis.Client, Store) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb, Store{RDB: rdb}
}

func chunkOf(publish bool, seqs ...int64) []Update {
	ups := make([]Update, len(seqs))
	for i, s := range seqs {
		ups[i] = Update{R: report("fleet-u", s), Publish: publish}
	}
	return ups
}

func TestClaim(t *testing.T) {
	mr, _, s := miniStore(t)
	ctx := context.Background()
	const topic = "topic-a"
	if err := mr.Set(TopicKey, topic); err != nil {
		t.Fatal(err)
	}
	mr.HSet(RebuildingKey, "1", "8")
	mr.HSet(OffsetsKey, "1", "3")

	claim := func(token int64, tp string, assign bool, p int32) (Claim, bool) {
		t.Helper()
		got, reset, err := s.Claim(ctx, token, tp, assign, []int32{p})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return got[p], reset
	}

	if got, _ := claim(5, topic, true, 0); got != (Claim{PrevOwner: -1, Stored: -1, Rebuilding: -1}) || mr.HGet(OffsetsKey, "0") != "-1" {
		t.Errorf("first claim = %+v, floor %q; want an explicit -1 floor", got, mr.HGet(OffsetsKey, "0"))
	}
	if got, _ := claim(5, topic, true, 1); got != (Claim{PrevOwner: -1, Stored: 3, Rebuilding: 8}) {
		t.Errorf("claim of a stored partition = %+v", got)
	}

	steps := []struct {
		name       string
		token      int64
		assign     bool
		wantFenced bool
		wantOwner  string
	}{
		{"rewind with a lower token is fenced", 4, false, true, "5"},
		{"assignment overwrites a higher owner (group recreated)", 2, true, false, "2"},
		{"rewind with a higher token after an owner rollback takes it", 6, false, false, "6"},
	}
	for _, st := range steps {
		got, _ := claim(st.token, topic, st.assign, 0)
		if got.Fenced != st.wantFenced || mr.HGet(OwnerKey, "0") != st.wantOwner {
			t.Errorf("%s: %+v, owner %q; want fenced=%v owner %s", st.name, got, mr.HGet(OwnerKey, "0"), st.wantFenced, st.wantOwner)
		}
	}
	mr.HDel(OwnerKey, "0")
	if got, _ := claim(6, topic, false, 0); got.Fenced || mr.HGet(OwnerKey, "0") != "6" {
		t.Errorf("rewind after the owner was wiped = %+v, owner %q; want it re-set to 6", got, mr.HGet(OwnerKey, "0"))
	}

	mr.HSet(DriverKey("fleet-x", "D-1"), "seq", "9")
	if _, err := mr.ZAdd(GeoKey("fleet-x"), 1, "D-1"); err != nil {
		t.Fatal(err)
	}
	if err := mr.Set("fleet:{fleet-x}:unrelated", "kept"); err != nil {
		t.Fatal(err)
	}
	if got, reset := claim(6, "topic-b", false, 0); !got.Fenced || reset || mr.HGet(OffsetsKey, "1") != "3" || !mr.Exists(DriverKey("fleet-x", "D-1")) {
		t.Errorf("rewind under another topic = %+v reset=%v; want fenced and nothing deleted", got, reset)
	}
	got, reset := claim(1, "topic-b", true, 1)
	if !reset || got.Stored != -1 || got.Rebuilding != -1 || mr.HGet(OwnerKey, "0") != "" {
		t.Errorf("assignment under another topic = %+v reset=%v; want owners, offsets and markers discarded", got, reset)
	}
	if mr.Exists(DriverKey("fleet-x", "D-1")) || mr.Exists(GeoKey("fleet-x")) {
		t.Error("positions of the other topic kept")
	}
	if !mr.Exists("fleet:{fleet-x}:unrelated") {
		t.Error("reset deleted a key that is not a position")
	}
	if tp, _ := mr.Get(TopicKey); tp != "topic-b" {
		t.Errorf("topic = %q, want topic-b", tp)
	}
}

func TestChunkFencedAndLost(t *testing.T) {
	mr, _, s := miniStore(t)
	ctx := context.Background()
	driver := DriverKey("fleet-u", "D-1")
	const topic = "topic-a"
	if _, _, err := s.Claim(ctx, 5, topic, true, []int32{0}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	steps := []struct {
		name      string
		before    func()
		token     int64
		expected  int64
		last      int64
		want      Outcome
		wantValue int64
	}{
		{name: "older generation is fenced", token: 4, expected: -1, last: 2, want: Fenced, wantValue: 5},
		{name: "owner rolled back below my token is lost, not fenced", before: func() { mr.HSet(OwnerKey, "0", "3") }, token: 5, expected: -1, last: 2, want: Lost, wantValue: -1},
		{name: "owner missing is lost", before: func() { mr.HDel(OwnerKey, "0") }, token: 5, expected: -1, last: 2, want: Lost, wantValue: -1},
		{name: "offset missing is lost", before: func() { mr.HSet(OwnerKey, "0", "5"); mr.HDel(OffsetsKey, "0") }, token: 5, expected: -1, last: 2, want: Lost, wantValue: -1},
		{name: "stored below expected is lost", before: func() { mr.HSet(OffsetsKey, "0", "1") }, token: 5, expected: 4, last: 6, want: Lost, wantValue: 1},
		{name: "another topic is fenced", before: func() { _ = mr.Set(TopicKey, "topic-b") }, token: 5, expected: 1, last: 2, want: Fenced, wantValue: -1},
		{name: "topic missing is lost", before: func() { mr.Del(TopicKey) }, token: 5, expected: 1, last: 2, want: Lost, wantValue: 1},
	}
	for _, st := range steps {
		if st.before != nil {
			st.before()
		}
		offBefore := mr.HGet(OffsetsKey, "0")
		res, err := s.ApplyChunk(ctx, 0, st.token, topic, st.expected, st.last, chunkOf(true, 1, 2, 3))
		if err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if res.Outcome != st.want || res.Value != st.wantValue {
			t.Errorf("%s: %+v, want outcome %d value %d", st.name, res, st.want, st.wantValue)
		}
		if mr.Exists(driver) || mr.HGet(OffsetsKey, "0") != offBefore {
			t.Errorf("%s: wrote state (driver %v, offset %q→%q)", st.name, mr.Exists(driver), offBefore, mr.HGet(OffsetsKey, "0"))
		}
	}
}

func TestChunkAlreadyAppliedChangesNothing(t *testing.T) {
	mr, rdb, s := miniStore(t)
	ctx := context.Background()
	sub := rdb.Subscribe(ctx, position.UpdatesChannel("fleet-u"))
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	const topic = "topic-a"
	if _, _, err := s.Claim(ctx, 1, topic, true, []int32{0}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	res, err := s.ApplyChunk(ctx, 0, 1, topic, -1, 2, chunkOf(true, 1, 2, 3))
	if err != nil || res.Outcome != Applied || !slices.Equal(res.Accepted, []bool{true, true, true}) {
		t.Fatalf("first run: %+v %v", res, err)
	}
	// Redis then rolls the hash back as if newer seqs never existed; a re-run
	// that applied anything would move it forward again.
	mr.HSet(DriverKey("fleet-u", "D-1"), "seq", "0")
	for _, expected := range []int64{-1, 2} {
		res, err := s.ApplyChunk(ctx, 0, 1, topic, expected, 2, chunkOf(true, 1, 2, 3))
		if err != nil || res.Outcome != Already {
			t.Fatalf("re-run expecting %d: %+v %v, want already", expected, res, err)
		}
	}
	if got := mr.HGet(DriverKey("fleet-u", "D-1"), "seq"); got != "0" {
		t.Errorf("seq = %q after an already-applied chunk, want untouched 0", got)
	}
	if res, err := s.ApplyChunk(ctx, 0, 1, topic, 2, 3, chunkOf(true, 4)); err != nil || res.Outcome != Applied {
		t.Fatalf("next chunk: %+v %v", res, err)
	}
	var got []int64
	for len(got) < 4 {
		select {
		case m := <-sub.Channel():
			var u position.Update
			if err := json.Unmarshal([]byte(m.Payload), &u); err != nil {
				t.Fatalf("decode: %v", err)
			}
			got = append(got, u.Seq)
		case <-time.After(2 * time.Second):
			t.Fatalf("published %v, waiting for seq 4", got)
		}
	}
	if !slices.Equal(got, []int64{1, 2, 3, 4}) {
		t.Errorf("published %v, want [1 2 3 4]: an already-applied chunk publishes nothing", got)
	}
}
