package projector

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Abdelwahab313/flotilla-stream/internal/position"
)

const (
	testGroup = "projector-test"
	testFleet = "fleet-t"
	// sentinel reports mark the end of a test's publishes: Redis delivers one
	// connection's messages in order, so once it arrives nothing earlier is
	// still on its way.
	sentinelDriver = "D-end"
)

func hasSeq(ups []Update, seq int64) bool {
	for _, u := range ups {
		if u.R.Seq == seq {
			return true
		}
	}
	return false
}

type failingStore struct {
	Store
	failSeq  int64
	attempts int
}

func (f *failingStore) ApplyChunk(ctx context.Context, p int32, token int64, topicID string, expected, last int64, ups []Update) (ChunkResult, error) {
	if hasSeq(ups, f.failSeq) {
		f.attempts++
		return ChunkResult{}, errors.New("redis down")
	}
	return f.Store.ApplyChunk(ctx, p, token, topicID, expected, last, ups)
}

// recordingStore records every attempted seq and, for records sent without
// publishing, whether a rebuilding marker was set. onSilent runs before every
// chunk carrying such a record.
type recordingStore struct {
	Store
	mr       *miniredis.Miniredis
	onSilent func()

	mu             sync.Mutex
	attempted      []int64
	silent         int
	silentNoMarker int
}

func (s *recordingStore) ApplyChunk(ctx context.Context, p int32, token int64, topicID string, expected, last int64, ups []Update) (ChunkResult, error) {
	s.mu.Lock()
	anySilent := false
	for _, u := range ups {
		s.attempted = append(s.attempted, u.R.Seq)
		if !u.Publish {
			anySilent = true
			s.silent++
			if !s.mr.Exists(RebuildingKey) {
				s.silentNoMarker++
			}
		}
	}
	s.mu.Unlock()
	if anySilent && s.onSilent != nil {
		s.onSilent()
	}
	return s.Store.ApplyChunk(ctx, p, token, topicID, expected, last, ups)
}

func (s *recordingStore) counts() (attempted []int64, silent, silentNoMarker int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.attempted), s.silent, s.silentNoMarker
}

func groupClient(t *testing.T, addrs []string, c *Consumer) *kgo.Client {
	t.Helper()
	kc, err := kgo.NewClient(append([]kgo.Opt{
		kgo.SeedBrokers(addrs...),
		kgo.ConsumerGroup(testGroup),
		kgo.ConsumeTopics(position.Topic),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
	}, c.ClientOpts()...)...)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	c.Client = kc
	return kc
}

func closeWithin(t *testing.T, kc *kgo.Client, d time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { kc.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("client Close blocked for %v (rebalance not released?)", d)
	}
}

// rig is one kfake cluster, one miniredis and a subscriber collecting every
// published update per driver.
type rig struct {
	t        *testing.T
	cluster  *kfake.Cluster
	topicID  string
	addrs    []string
	producer *kgo.Client
	mr       *miniredis.Miniredis
	rdb      *redis.Client
	sentinel int64
	// sentinelOffset is where the last sentinel report landed.
	sentinelOffset int64

	mu        sync.Mutex
	published map[string][]int64
}

func newRig(t *testing.T, partitions int32) *rig {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, position.Topic))
	if err != nil {
		t.Fatalf("kfake: %v", err)
	}
	t.Cleanup(cluster.Close)
	r := &rig{t: t, cluster: cluster, addrs: cluster.ListenAddrs(), published: map[string][]int64{}}
	r.producer, err = kgo.NewClient(kgo.SeedBrokers(r.addrs...), kgo.DefaultProduceTopic(position.Topic), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatalf("producer: %v", err)
	}
	t.Cleanup(r.producer.Close)
	if r.topicID, err = TopicID(context.Background(), r.producer); err != nil {
		t.Fatalf("topic id: %v", err)
	}
	r.mr = miniredis.RunT(t)
	r.rdb = redis.NewClient(&redis.Options{Addr: r.mr.Addr()})
	t.Cleanup(func() { _ = r.rdb.Close() })

	ctx := context.Background()
	sub := r.rdb.Subscribe(ctx, position.UpdatesChannel(testFleet))
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { _ = sub.Close(); <-done })
	go func() {
		defer close(done)
		for m := range sub.Channel() {
			var u position.Update
			if err := json.Unmarshal([]byte(m.Payload), &u); err != nil {
				t.Errorf("decode update: %v", err)
				continue
			}
			r.mu.Lock()
			r.published[u.DriverID] = append(r.published[u.DriverID], u.Seq)
			r.mu.Unlock()
		}
	}()
	return r
}

func rep(driver string, seq int64) position.Reported {
	r := report(testFleet, seq)
	r.DriverID = driver
	r.EventID = position.EventID(testFleet, driver, seq)
	return r
}

// produce writes the reports to partition p and returns the last offset.
func (r *rig) produce(p int32, reps ...position.Reported) int64 {
	r.t.Helper()
	var last int64
	for _, rp := range reps {
		v, _ := json.Marshal(rp)
		rec, err := r.producer.ProduceSync(context.Background(), &kgo.Record{Partition: p, Key: []byte(testFleet + ":" + rp.DriverID), Value: v}).First()
		if err != nil {
			r.t.Fatalf("produce: %v", err)
		}
		last = rec.Offset
	}
	return last
}

func (r *rig) run(store Projection, configure ...func(*Consumer)) (c *Consumer, stop func()) {
	r.t.Helper()
	c = &Consumer{Store: store, Tracer: noop.NewTracerProvider().Tracer("test"), TopicID: r.topicID}
	for _, f := range configure {
		f(c)
	}
	kc := groupClient(r.t, r.addrs, c)
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-runErr; err != nil {
				r.t.Errorf("run: %v", err)
			}
			closeWithin(r.t, kc, 10*time.Second)
		})
	}
	r.t.Cleanup(stop)
	return c, stop
}

func checkEvery(d time.Duration) func(*Consumer) { return func(c *Consumer) { c.CheckEvery = d } }

func (r *rig) storedOffset(p int32) string { return r.mr.HGet(OffsetsKey, strconv.Itoa(int(p))) }

func (r *rig) driverSeq(driver string) string { return r.mr.HGet(DriverKey(testFleet, driver), "seq") }

// waitOwned waits until the consumer claimed the partitions, so records
// produced afterwards are live.
func (r *rig) waitOwned(partitions ...int32) {
	r.t.Helper()
	waitFor(r.t, 15*time.Second, func() bool {
		for _, p := range partitions {
			if r.mr.HGet(OwnerKey, strconv.Itoa(int(p))) == "" {
				return false
			}
		}
		return true
	}, "partitions to be claimed")
}

// waitRecorded waits until Redis has recorded offset last for each partition.
func (r *rig) waitRecorded(last map[int32]int64) {
	r.t.Helper()
	waitFor(r.t, 15*time.Second, func() bool {
		for p, o := range last {
			if r.storedOffset(p) != strconv.FormatInt(o, 10) {
				return false
			}
		}
		return true
	}, "stored offsets to reach the log end")
}

// settledPublished returns every driver's published seqs once a fresh sentinel
// report on partition p has been published, without the sentinel's own.
func (r *rig) settledPublished(p int32) map[string][]int64 {
	r.t.Helper()
	r.sentinel++
	seq := r.sentinel
	r.sentinelOffset = r.produce(p, rep(sentinelDriver, seq))
	waitFor(r.t, 15*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Contains(r.published[sentinelDriver], seq)
	}, "the sentinel update")
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string][]int64, len(r.published))
	for d, s := range r.published {
		if d != sentinelDriver {
			out[d] = slices.Clone(s)
		}
	}
	return out
}

func (r *rig) waitNoMarker() {
	r.t.Helper()
	waitFor(r.t, 10*time.Second, func() bool { return !r.mr.Exists(RebuildingKey) }, "rebuilding marker to clear")
}

// snapshot captures every hash and sorted set in Redis; restore puts Redis
// back to exactly that state, as a restore from an older AOF or RDB would.
func (r *rig) snapshot() (restore func()) {
	r.t.Helper()
	strs := map[string]string{}
	hashes := map[string]map[string]string{}
	zsets := map[string]map[string]float64{}
	for _, k := range r.mr.Keys() {
		switch r.mr.Type(k) {
		case "string":
			strs[k], _ = r.mr.Get(k)
		case "hash":
			fields, _ := r.mr.HKeys(k)
			hashes[k] = map[string]string{}
			for _, f := range fields {
				hashes[k][f] = r.mr.HGet(k, f)
			}
		case "zset":
			members, _ := r.mr.ZMembers(k)
			zsets[k] = map[string]float64{}
			for _, m := range members {
				zsets[k][m], _ = r.mr.ZScore(k, m)
			}
		default:
			r.t.Fatalf("snapshot: key %s of type %s", k, r.mr.Type(k))
		}
	}
	return func() {
		r.mr.FlushAll()
		for k, v := range strs {
			if err := r.mr.Set(k, v); err != nil {
				r.t.Fatalf("restore %s: %v", k, err)
			}
		}
		for k, fs := range hashes {
			for f, v := range fs {
				r.mr.HSet(k, f, v)
			}
		}
		for k, ms := range zsets {
			for m, s := range ms {
				if _, err := r.mr.ZAdd(k, s, m); err != nil {
					r.t.Fatalf("restore %s: %v", k, err)
				}
			}
		}
	}
}

func waitFor(t *testing.T, d time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seqRange(from, to int64) []int64 {
	var s []int64
	for i := from; i <= to; i++ {
		s = append(s, i)
	}
	return s
}

func assertStrictlyIncreasing(t *testing.T, pubs map[string][]int64) {
	t.Helper()
	for d, seqs := range pubs {
		for i := 1; i < len(seqs); i++ {
			if seqs[i] <= seqs[i-1] {
				t.Errorf("driver %s published %v: not strictly increasing", d, seqs)
				break
			}
		}
	}
}

func kafkaCommitted(t *testing.T, r *rig, p int32) int64 {
	t.Helper()
	offs, err := kadm.NewClient(r.producer).FetchOffsets(context.Background(), testGroup)
	if err != nil {
		t.Fatalf("fetch offsets: %v", err)
	}
	if o, ok := offs.Lookup(position.Topic, p); ok {
		return o.At
	}
	return -1
}

func TestConsumerFailureLeavesBatchUncommittedAndRerunConverges(t *testing.T) {
	r := newRig(t, 1)
	failing := &failingStore{Store: Store{RDB: r.rdb}, failSeq: 3}
	c := &Consumer{Store: failing, Tracer: noop.NewTracerProvider().Tracer("test"), RetryDelays: []time.Duration{time.Millisecond, time.Millisecond}, TopicID: r.topicID}
	kc := groupClient(t, r.addrs, c)
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(context.Background()) }()
	r.waitOwned(0)
	r.produce(0, rep("D-1", 1))
	r.waitRecorded(map[int32]int64{0: 0})
	for seq := int64(2); seq <= 5; seq++ {
		r.produce(0, rep("D-1", seq))
	}
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("Run returned nil, want the apply error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the store kept failing")
	}
	closeWithin(t, kc, 10*time.Second)
	if failing.attempts != 3 {
		t.Errorf("attempts at the chunk with seq 3 = %d, want 3", failing.attempts)
	}
	if o, _ := strconv.ParseInt(r.storedOffset(0), 10, 64); o >= 2 {
		t.Fatalf("stored offset = %d, want below 2 (seq 3 at offset 2 failed)", o)
	}
	if o := kafkaCommitted(t, r, 0); o > 2 {
		t.Fatalf("committed offset = %d, want at most 2 (record 3 failed and must be redelivered)", o)
	}

	_, stop := r.run(Store{RDB: r.rdb})
	r.waitRecorded(map[int32]int64{0: 4})
	pubs := r.settledPublished(0)
	stop()
	if seq := r.driverSeq("D-1"); seq != "5" {
		t.Errorf("stored seq = %q, want 5", seq)
	}
	if got, want := pubs["D-1"], seqRange(1, 5); !slices.Equal(got, want) {
		t.Fatalf("published %v, want exactly one update per accepted seq %v", got, want)
	}
}

func TestConsumerSkipsInvalidRecords(t *testing.T) {
	r := newRig(t, 1)
	c, stop := r.run(Store{RDB: r.rdb})
	r.waitOwned(0)
	bad := rep("D-1", 1)
	bad.Lat = 86
	empty := rep("D-1", 2)
	empty.DriverID = ""
	r.produce(0, bad, empty)
	if err := r.producer.ProduceSync(context.Background(), &kgo.Record{Partition: 0, Value: []byte("not json")}).FirstErr(); err != nil {
		t.Fatalf("produce: %v", err)
	}
	last := r.produce(0, rep("D-1", 3))
	r.waitRecorded(map[int32]int64{0: last})
	stop()

	if c.skipped != 3 {
		t.Errorf("skipped = %d, want 3", c.skipped)
	}
	for _, k := range r.mr.Keys() {
		if k != DriverKey(testFleet, "D-1") && k != GeoKey(testFleet) && k != OffsetsKey && k != OwnerKey && k != TopicKey {
			t.Errorf("unexpected key written: %q", k)
		}
	}
	if seq := r.driverSeq("D-1"); seq != "3" {
		t.Errorf("stored seq = %q, want 3", seq)
	}
}

// seedPrefix puts Redis in the state a member with token 0 leaves after
// applying reps as offsets 0..len-1 of partition 0.
func seedPrefix(t *testing.T, s Store, topicID string, reps []position.Reported) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := s.Claim(ctx, 0, topicID, true, []int32{0}); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	ups := make([]Update, len(reps))
	for i, rp := range reps {
		ups[i] = Update{R: rp}
	}
	if res, err := s.ApplyChunk(ctx, 0, 0, topicID, -1, int64(len(reps)-1), ups); err != nil || res.Outcome != Applied {
		t.Fatalf("seed: %+v %v", res, err)
	}
}

func TestResumesFromRedisOffsetNotKafkaCommit(t *testing.T) {
	cases := []struct {
		name          string
		kafkaCommit   int64
		wantPublished []int64
	}{
		// Kafka's commit past Redis's offset means Redis lost applied (and
		// published) writes; they replay without publishing.
		{"kafka ahead of redis", 8, []int64{9, 10}},
		{"kafka behind redis", 1, seqRange(5, 10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := newRig(t, 1)
			var reps []position.Reported
			for seq := int64(1); seq <= 10; seq++ {
				reps = append(reps, rep("D-1", seq))
			}
			last := r.produce(0, reps...)
			s := Store{RDB: r.rdb}
			seedPrefix(t, s, r.topicID, reps[:4])
			var offs kadm.Offsets
			offs.AddOffset(position.Topic, 0, tc.kafkaCommit, -1)
			resp, err := kadm.NewClient(r.producer).CommitOffsets(ctx, testGroup, offs)
			if err == nil {
				err = resp.Error()
			}
			if err != nil {
				t.Fatalf("seed kafka commit: %v", err)
			}

			store := &recordingStore{Store: s, mr: r.mr}
			_, stop := r.run(store)
			r.waitRecorded(map[int32]int64{0: last})
			r.waitNoMarker()
			pubs := r.settledPublished(0)
			stop()

			if attempted, _, _ := store.counts(); len(attempted) < 6 || !slices.Equal(attempted[:6], seqRange(5, 10)) {
				t.Errorf("applied seqs %v, want %v first (resume at Redis offset + 1)", attempted, seqRange(5, 10))
			}
			if seq := r.driverSeq("D-1"); seq != "10" {
				t.Errorf("stored seq = %q, want 10", seq)
			}
			if got := pubs["D-1"]; !slices.Equal(got, tc.wantPublished) {
				t.Errorf("published %v, want %v", got, tc.wantPublished)
			}
		})
	}
}

func TestHandoverMidRebuildKeepsReplayBound(t *testing.T) {
	r := newRig(t, 1)
	var reps []position.Reported
	for seq := int64(1); seq <= 10; seq++ {
		reps = append(reps, rep("D-1", seq))
	}
	last := r.produce(0, reps...)
	s := Store{RDB: r.rdb}
	seedPrefix(t, s, r.topicID, reps[:4])
	r.mr.HSet(RebuildingKey, "0", "8")

	store := &recordingStore{Store: s, mr: r.mr}
	_, stop := r.run(store)
	r.waitRecorded(map[int32]int64{0: last})
	r.waitNoMarker()
	pubs := r.settledPublished(0)
	stop()
	if got := pubs["D-1"]; !slices.Equal(got, []int64{10}) {
		t.Errorf("published %v, want only seq 10 (offsets up to 8 replay silently)", got)
	}
	if _, silent, noMarker := store.counts(); silent != 5 || noMarker != 0 {
		t.Errorf("silent applies = %d (without marker %d), want 5 under the marker", silent, noMarker)
	}
}

func TestStartsAtLogStartWithoutStoredOffset(t *testing.T) {
	const partitions = 3
	r := newRig(t, partitions)
	// Per driver: reordered, duplicated and stale reports; max seq is 6 + i.
	pattern := []int64{1, 2, 4, 3, 5, 5, 2, 6}
	drivers := []string{"D-0", "D-1", "D-2", "D-3", "D-4", "D-5"}
	maxSeq := map[string]int64{}
	last := map[int32]int64{}
	for step := range pattern {
		for i, d := range drivers {
			seq := pattern[step]
			if step == len(pattern)-1 {
				seq += int64(i)
			}
			maxSeq[d] = max(maxSeq[d], seq)
			p := int32(i % partitions)
			last[p] = r.produce(p, rep(d, seq))
		}
	}

	store := &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}
	_, stop := r.run(store)
	r.waitRecorded(last)
	r.waitNoMarker()

	for _, d := range drivers {
		if got, want := r.driverSeq(d), strconv.FormatInt(maxSeq[d], 10); got != want {
			t.Errorf("driver %s seq = %s, want the log maximum %s", d, got, want)
		}
	}
	if _, silent, noMarker := store.counts(); silent != len(pattern)*len(drivers) || noMarker != 0 {
		t.Errorf("silent applies = %d (without marker %d), want %d all under the marker", silent, noMarker, len(pattern)*len(drivers))
	}
	if pubs := r.settledPublished(0); len(pubs) != 0 {
		t.Fatalf("published during a full rebuild: %v", pubs)
	}

	// After the rebuild, live records publish again.
	for i, d := range drivers {
		p := int32(i % partitions)
		last[p] = r.produce(p, rep(d, maxSeq[d]+1))
	}
	r.waitRecorded(last)
	pubs := r.settledPublished(0)
	stop()
	for _, d := range drivers {
		if got, want := pubs[d], []int64{maxSeq[d] + 1}; !slices.Equal(got, want) {
			t.Errorf("driver %s published %v after the rebuild, want %v", d, got, want)
		}
	}
}

// Redis comes back from an older prefix of its command stream: owner and
// offset as this member left them at offset A, state as of A, while the
// member had applied up to B. D-S reported only between A and B.
func TestRestoreToEarlierPrefixIsReplayed(t *testing.T) {
	cases := []struct {
		name         string
		check        time.Duration
		loadContinue bool
	}{
		{"load continues, found by the chunk script", time.Hour, true},
		{"idle, found by the periodic check", 50 * time.Millisecond, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 1)
			store := &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}
			_, stop := r.run(store, checkEvery(tc.check))
			r.waitOwned(0)

			var phase []position.Reported
			for seq := int64(1); seq <= 5; seq++ {
				phase = append(phase, rep("D-1", seq), rep("D-2", seq))
			}
			r.waitRecorded(map[int32]int64{0: r.produce(0, phase...)})
			restore := r.snapshot()

			phase = phase[:0]
			for seq := int64(6); seq <= 8; seq++ {
				phase = append(phase, rep("D-1", seq), rep("D-2", seq), rep("D-S", seq-5))
			}
			b := r.produce(0, phase...)
			r.waitRecorded(map[int32]int64{0: b})
			waitFor(t, 10*time.Second, func() bool { return kafkaCommitted(t, r, 0) == b+1 }, "kafka commit")
			committedBefore := b + 1
			restore()

			want := map[string]int64{"D-1": 8, "D-2": 8, "D-S": 3}
			end := b
			if tc.loadContinue {
				end = r.produce(0, rep("D-1", 9), rep("D-2", 9), rep("D-1", 10), rep("D-2", 10))
				want["D-1"], want["D-2"] = 10, 10
			}
			r.waitRecorded(map[int32]int64{0: end})
			r.waitNoMarker()
			pubs := r.settledPublished(0)
			stop()

			for d, seq := range want {
				if got := r.driverSeq(d); got != strconv.FormatInt(seq, 10) {
					t.Errorf("driver %s seq = %s, want the log maximum %d", d, got, seq)
				}
			}
			if _, silent, noMarker := store.counts(); silent == 0 || noMarker != 0 {
				t.Errorf("silent applies = %d (without marker %d), want a replay under the marker", silent, noMarker)
			}
			assertStrictlyIncreasing(t, pubs)
			// Records already in the log when the rewind listed its end replay
			// silently, so seqs 9 and 10 are written but not published.
			for d, seq := range map[string]int64{"D-1": 8, "D-2": 8, "D-S": 3} {
				if got := pubs[d]; !slices.Equal(got, seqRange(1, seq)) {
					t.Errorf("driver %s published %v, want each seq once %v", d, got, seqRange(1, seq))
				}
			}
			if got := kafkaCommitted(t, r, 0); got < committedBefore {
				t.Errorf("kafka commit moved back from %d to %d", committedBefore, got)
			}
		})
	}
}

// gateStore blocks the chunk carrying seq gate until release is closed.
type gateStore struct {
	*recordingStore
	gate     int64
	blocked  chan struct{}
	release  chan struct{}
	gateOnce sync.Once
}

func (g *gateStore) ApplyChunk(ctx context.Context, p int32, token int64, topicID string, expected, last int64, ups []Update) (ChunkResult, error) {
	if hasSeq(ups, g.gate) {
		g.gateOnce.Do(func() {
			close(g.blocked)
			<-g.release
		})
	}
	return g.recordingStore.ApplyChunk(ctx, p, token, topicID, expected, last, ups)
}

func TestRewindDiscardsBufferedFetches(t *testing.T) {
	r := newRig(t, 1)
	store := &gateStore{recordingStore: &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}, gate: 6, blocked: make(chan struct{}), release: make(chan struct{})}
	c, stop := r.run(store, checkEvery(time.Hour))
	r.waitOwned(0)
	// One driver with seq = offset + 1, so attempted seqs show the read order.
	var reps []position.Reported
	for seq := int64(1); seq <= 5; seq++ {
		reps = append(reps, rep("D-1", seq))
	}
	r.waitRecorded(map[int32]int64{0: r.produce(0, reps...)})
	r.produce(0, rep("D-1", 6))
	<-store.blocked
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(store.release) }) }
	t.Cleanup(release) // runs before stop, so a failed wait does not hang
	const more = 1200
	for seq := int64(7); seq < 7+more; seq++ {
		v, _ := json.Marshal(rep("D-1", seq))
		r.producer.Produce(context.Background(), &kgo.Record{Partition: 0, Value: v}, func(_ *kgo.Record, err error) {
			if err != nil {
				t.Errorf("produce: %v", err)
			}
		})
	}
	if err := r.producer.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool { return c.Client.BufferedFetchRecords() > 0 }, "records buffered behind the blocked chunk")

	// Redis restored to the prefix as of offset 2 (seq 3).
	r.mr.HSet(DriverKey(testFleet, "D-1"), "seq", "3")
	r.mr.HSet(OffsetsKey, "0", "2")
	release()
	lastSeq := int64(6 + more)
	r.waitRecorded(map[int32]int64{0: lastSeq - 1})
	pubs := r.settledPublished(0)
	stop()

	attempted, _, _ := store.counts()
	i := slices.Index(attempted, 6)
	if i < 0 || i+1 >= len(attempted) || attempted[i+1] != 4 {
		t.Fatalf("after the rewind at seq 6, next attempted = %v, want 4 (offset 3): buffered records were not discarded", attempted[i+1:min(len(attempted), i+4)])
	}
	if got := r.driverSeq("D-1"); got != strconv.FormatInt(lastSeq, 10) {
		t.Errorf("seq = %s, want %d", got, lastSeq)
	}
	// The rewind replays silently up to the log end it saw.
	if got := pubs["D-1"]; !slices.Equal(got, seqRange(1, 5)) {
		t.Errorf("published %d updates, want 1..5 only", len(got))
	}
}

func TestWipeWhileIdleRebuildsWithoutPublishing(t *testing.T) {
	cases := []struct {
		name       string
		secondWipe bool
	}{
		{"one wipe", false},
		{"second wipe during the first replay chunk", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const partitions = 2
			r := newRig(t, partitions)
			store := &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}
			if tc.secondWipe {
				var once sync.Once
				store.onSilent = func() { once.Do(r.mr.FlushAll) }
			}
			_, stop := r.run(store, checkEvery(50*time.Millisecond))
			r.waitOwned(0, 1)
			drivers := []string{"D-0", "D-1", "D-2", "D-3"}
			last := map[int32]int64{}
			for seq := int64(1); seq <= 4; seq++ {
				for i, d := range drivers {
					p := int32(i % partitions)
					last[p] = r.produce(p, rep(d, seq))
				}
			}
			r.waitRecorded(last)
			before := r.settledPublished(0)
			last[0] = r.sentinelOffset

			r.mr.FlushAll()
			waitFor(t, 10*time.Second, func() bool { return r.mr.Exists(RebuildingKey) || r.storedOffset(0) != "" }, "the rebuild to start")
			r.waitRecorded(last)
			r.waitNoMarker()
			after := r.settledPublished(0)
			stop()

			for _, d := range drivers {
				if got := r.driverSeq(d); got != "4" {
					t.Errorf("driver %s seq = %s after the rebuild, want 4", d, got)
				}
			}
			if _, silent, noMarker := store.counts(); silent < 4*len(drivers) || noMarker != 0 {
				t.Errorf("silent applies = %d (without marker %d), want at least %d under the marker", silent, noMarker, 4*len(drivers))
			}
			for _, d := range drivers {
				if !slices.Equal(before[d], seqRange(1, 4)) || !slices.Equal(after[d], before[d]) {
					t.Errorf("driver %s published %v before the wipe and %v after, want %v and nothing more", d, before[d], after[d], seqRange(1, 4))
				}
			}
		})
	}
}

func TestOlderGenerationIsFenced(t *testing.T) {
	r := newRig(t, 2)
	c, stop := r.run(Store{RDB: r.rdb})
	r.waitOwned(0, 1)
	last := r.produce(0, rep("D-1", 1), rep("D-1", 2))
	r.waitRecorded(map[int32]int64{0: last})
	committed := last + 1
	waitFor(t, 10*time.Second, func() bool { return kafkaCommitted(t, r, 0) == committed }, "kafka commit")

	// A member of a later generation took partition 0 in Redis.
	owner, _ := strconv.ParseInt(r.mr.HGet(OwnerKey, "0"), 10, 64)
	r.mr.HSet(OwnerKey, "0", strconv.FormatInt(owner+10, 10))
	r.produce(0, rep("D-1", 3))
	waitFor(t, 10*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.parts[0] != nil && c.parts[0].fenced
	}, "partition 0 to be fenced")
	if err := c.Ready(context.Background()); err == nil {
		t.Error("ready while a partition is fenced")
	}
	if paused := c.Client.PauseFetchPartitions(nil); !slices.Equal(paused[position.Topic], []int32{0}) {
		t.Errorf("paused partitions = %v, want partition 0", paused)
	}
	pubs := r.settledPublished(1)
	stop()

	if got := r.driverSeq("D-1"); got != "2" {
		t.Errorf("seq = %s, want 2: a fenced member writes nothing", got)
	}
	if got := r.storedOffset(0); got != strconv.FormatInt(last, 10) {
		t.Errorf("stored offset = %s, want %d", got, last)
	}
	if got := pubs["D-1"]; !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("published %v, want [1 2]", got)
	}
	if got := kafkaCommitted(t, r, 0); got != committed {
		t.Errorf("kafka commit moved from %d to %d on a fenced partition", committed, got)
	}
}

func TestReplayNeverMovesKafkaCommitBack(t *testing.T) {
	r := newRig(t, 1)
	store := &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}
	var committed atomic.Int64
	var lowest sync.Map
	adm := kadm.NewClient(r.producer)
	store.onSilent = func() {
		offs, err := adm.FetchOffsets(context.Background(), testGroup)
		if err != nil {
			return
		}
		if o, ok := offs.Lookup(position.Topic, 0); ok && o.At < committed.Load() {
			lowest.Store("seen", o.At)
		}
	}
	_, stop := r.run(store, checkEvery(50*time.Millisecond))
	r.waitOwned(0)
	// More than two polls' worth, so the replay is committed batch by batch.
	const n = 1200
	for seq := int64(1); seq <= n; seq++ {
		v, _ := json.Marshal(rep("D-1", seq))
		r.producer.Produce(context.Background(), &kgo.Record{Partition: 0, Value: v}, func(_ *kgo.Record, err error) {
			if err != nil {
				t.Errorf("produce: %v", err)
			}
		})
	}
	if err := r.producer.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	r.waitRecorded(map[int32]int64{0: n - 1})
	committed.Store(n)
	waitFor(t, 10*time.Second, func() bool { return kafkaCommitted(t, r, 0) == n }, "kafka commit")

	r.mr.FlushAll()
	waitFor(t, 10*time.Second, func() bool { return r.mr.Exists(RebuildingKey) }, "the rebuild to start")
	r.waitRecorded(map[int32]int64{0: n - 1})
	r.waitNoMarker()
	stop()
	if _, silent, _ := store.counts(); silent < n {
		t.Fatalf("silent applies = %d, want the whole partition (%d) replayed", silent, n)
	}
	if got, ok := lowest.Load("seen"); ok {
		t.Errorf("kafka commit moved back to %d during the replay, from %d", got, n)
	}
	if got := kafkaCommitted(t, r, 0); got != n {
		t.Errorf("kafka commit = %d after the replay, want %d", got, n)
	}
}

func TestRedisStateOfAnotherTopicIsDiscarded(t *testing.T) {
	r := newRig(t, 1)
	var reps []position.Reported
	for seq := int64(1); seq <= 10; seq++ {
		reps = append(reps, rep("D-1", seq))
	}
	last := r.produce(0, reps...)
	if err := r.mr.Set(TopicKey, "another-topic"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	r.mr.HSet(OwnerKey, "0", "0")
	r.mr.HSet(OffsetsKey, "0", "5")
	r.mr.HSet(RebuildingKey, "0", "7")
	// The old incarnation's seqs can be above the new log's, and its drivers
	// absent from it.
	r.mr.HSet(DriverKey(testFleet, "D-1"), "seq", "100")
	r.mr.HSet(DriverKey(testFleet, "D-old"), "seq", "50")
	if _, err := r.mr.ZAdd(GeoKey(testFleet), 1, "D-old"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	store := &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}
	_, stop := r.run(store)
	r.waitRecorded(map[int32]int64{0: last})
	r.waitNoMarker()
	pubs := r.settledPublished(0)
	stop()

	attempted, silent, _ := store.counts()
	if len(attempted) == 0 || attempted[0] != 1 || silent != len(reps) {
		t.Errorf("attempted %v with %d silent, want a silent rebuild of all %d records from the log start", attempted, silent, len(reps))
	}
	if got, _ := r.mr.Get(TopicKey); got != r.topicID {
		t.Errorf("stored topic = %q, want %q", got, r.topicID)
	}
	if got := r.driverSeq("D-1"); got != "10" {
		t.Errorf("seq = %s, want 10 from the new log", got)
	}
	if members, _ := r.mr.ZMembers(GeoKey(testFleet)); r.mr.Exists(DriverKey(testFleet, "D-old")) || slices.Contains(members, "D-old") {
		t.Errorf("driver of the old topic kept: geo members %v", members)
	}
	if len(pubs["D-1"]) != 0 {
		t.Errorf("published %v during the rebuild", pubs["D-1"])
	}
}

func produceAsync(t *testing.T, r *rig, p int32, reps []position.Reported) {
	t.Helper()
	for _, rp := range reps {
		v, _ := json.Marshal(rp)
		r.producer.Produce(context.Background(), &kgo.Record{Partition: p, Value: v}, func(_ *kgo.Record, err error) {
			if err != nil {
				t.Errorf("produce: %v", err)
			}
		})
	}
	if err := r.producer.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

// A recreated consumer group restarts its generations at 1, below the owner
// Redis still holds.
func TestRecreatedGroupTakesOverHigherOwner(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, 1)
	var reps []position.Reported
	for seq := int64(1); seq <= 510; seq++ {
		reps = append(reps, rep("D-1", seq))
	}
	produceAsync(t, r, 0, reps)
	s := Store{RDB: r.rdb}
	if _, _, err := s.Claim(ctx, 7, r.topicID, true, []int32{0}); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if res, err := s.ApplyChunk(ctx, 0, 7, r.topicID, -1, 500, []Update{{R: reps[500]}}); err != nil || res.Outcome != Applied {
		t.Fatalf("seed: %+v %v", res, err)
	}

	c, stop := r.run(s)
	r.waitRecorded(map[int32]int64{0: 509})
	pubs := r.settledPublished(0)
	stop()

	if owner, _ := strconv.Atoi(r.mr.HGet(OwnerKey, "0")); owner >= 7 {
		t.Errorf("owner = %d, want the new group's generation", owner)
	}
	if err := c.Ready(ctx); err != nil {
		t.Errorf("not ready: %v", err)
	}
	if got := r.driverSeq("D-1"); got != "510" {
		t.Errorf("seq = %s, want 510", got)
	}
	if got := pubs["D-1"]; !slices.Equal(got, seqRange(502, 510)) {
		t.Errorf("published %v, want %v", got, seqRange(502, 510))
	}
}

// claimHookStore runs hook before a claim made by a rewind once armed.
type claimHookStore struct {
	Store
	armed atomic.Bool
	hook  func()
}

func (s *claimHookStore) Claim(ctx context.Context, token int64, topicID string, assign bool, partitions []int32) (map[int32]Claim, bool, error) {
	if !assign && s.armed.CompareAndSwap(true, false) {
		s.hook()
	}
	return s.Store.Claim(ctx, token, topicID, assign, partitions)
}

func TestZombieRewindFindsHigherOwnerIsFenced(t *testing.T) {
	r := newRig(t, 2)
	store := &claimHookStore{Store: Store{RDB: r.rdb}}
	var token int64
	store.hook = func() {
		// Another member, of a later generation, claimed the wiped Redis first.
		if err := r.mr.Set(TopicKey, r.topicID); err != nil {
			t.Errorf("hook: %v", err)
		}
		r.mr.HSet(OwnerKey, "0", strconv.FormatInt(token+5, 10))
	}
	c, stop := r.run(store, checkEvery(50*time.Millisecond))
	r.waitOwned(0, 1)
	r.waitRecorded(map[int32]int64{0: r.produce(0, rep("D-1", 1), rep("D-1", 2))})
	token, _ = strconv.ParseInt(r.mr.HGet(OwnerKey, "0"), 10, 64)
	store.armed.Store(true)

	r.mr.FlushAll()
	waitFor(t, 10*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.parts[0] != nil && c.parts[0].fenced
	}, "partition 0 to be fenced")
	if err := c.Ready(context.Background()); err == nil {
		t.Error("ready while a partition is fenced")
	}
	if paused := c.Client.PauseFetchPartitions(nil); !slices.Contains(paused[position.Topic], 0) {
		t.Errorf("paused partitions = %v, want partition 0", paused)
	}
	pubs := r.settledPublished(1)
	stop()

	if r.mr.Exists(DriverKey(testFleet, "D-1")) || r.storedOffset(0) != "" {
		t.Errorf("fenced zombie wrote: driver %v, offset %q", r.mr.Exists(DriverKey(testFleet, "D-1")), r.storedOffset(0))
	}
	if got := r.mr.HGet(OwnerKey, "0"); got != strconv.FormatInt(token+5, 10) {
		t.Errorf("owner = %s, want the later generation's %d", got, token+5)
	}
	if got := pubs["D-1"]; !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("published %v, want [1 2]", got)
	}
}

// After a wipe, records beyond what this member applied may have been
// published by another member; they replay silently up to the log end.
func TestRewindBoundCoversLogEnd(t *testing.T) {
	r := newRig(t, 1)
	store := &gateStore{recordingStore: &recordingStore{Store: Store{RDB: r.rdb}, mr: r.mr}, gate: 6, blocked: make(chan struct{}), release: make(chan struct{})}
	_, stop := r.run(store, checkEvery(time.Hour))
	r.waitOwned(0)
	var reps []position.Reported
	for seq := int64(1); seq <= 5; seq++ {
		reps = append(reps, rep("D-1", seq))
	}
	r.waitRecorded(map[int32]int64{0: r.produce(0, reps...)})
	r.produce(0, rep("D-1", 6))
	<-store.blocked
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(store.release) }) }
	t.Cleanup(release)
	last := r.produce(0, rep("D-1", 7), rep("D-1", 8), rep("D-1", 9), rep("D-1", 10))
	r.mr.FlushAll()
	release()
	r.waitRecorded(map[int32]int64{0: last})
	r.waitNoMarker()
	pubs := r.settledPublished(0)
	stop()

	if got := r.driverSeq("D-1"); got != "10" {
		t.Errorf("seq = %s, want 10", got)
	}
	if got := pubs["D-1"]; !slices.Equal(got, seqRange(1, 5)) {
		t.Errorf("published %v, want %v: records up to the log end at the rewind replay silently", got, seqRange(1, 5))
	}
}

func TestFailedKafkaCommitIsFatal(t *testing.T) {
	r := newRig(t, 1)
	var calls atomic.Int32
	r.cluster.ControlKey(int16(kmsg.OffsetCommit), func(kr kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		calls.Add(1)
		req := kr.(*kmsg.OffsetCommitRequest)
		resp := req.ResponseKind().(*kmsg.OffsetCommitResponse)
		for _, rt := range req.Topics {
			st := kmsg.NewOffsetCommitResponseTopic()
			st.Topic = rt.Topic
			st.TopicID = rt.TopicID
			for _, rp := range rt.Partitions {
				sp := kmsg.NewOffsetCommitResponseTopicPartition()
				sp.Partition = rp.Partition
				sp.ErrorCode = kerr.GroupAuthorizationFailed.Code
				st.Partitions = append(st.Partitions, sp)
			}
			resp.Topics = append(resp.Topics, st)
		}
		return resp, nil, true
	})
	c := &Consumer{Store: Store{RDB: r.rdb}, Tracer: noop.NewTracerProvider().Tracer("test"), RetryDelays: []time.Duration{time.Millisecond, time.Millisecond}, TopicID: r.topicID}
	kc := groupClient(t, r.addrs, c)
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(context.Background()) }()
	r.waitOwned(0)
	r.produce(0, rep("D-1", 1))
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("Run returned nil, want the commit error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept going after its commits failed")
	}
	closeWithin(t, kc, 10*time.Second)
	if got := calls.Load(); got < 3 {
		t.Errorf("commit attempts = %d, want 3 (one try and two retries)", got)
	}
}

// runUntilExit starts a consumer whose Run is expected to return an error.
func (r *rig) runUntilExit(store Projection, topicID string, configure ...func(*Consumer)) (c *Consumer, runErr <-chan error) {
	r.t.Helper()
	c = &Consumer{Store: store, Tracer: noop.NewTracerProvider().Tracer("test"), TopicID: topicID}
	for _, f := range configure {
		f(c)
	}
	kc := groupClient(r.t, r.addrs, c)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- c.Run(ctx) }()
	r.t.Cleanup(func() { cancel(); closeWithin(r.t, kc, 10*time.Second) })
	return c, errc
}

func waitExit(t *testing.T, runErr <-chan error) error {
	t.Helper()
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("Run returned nil, want an error")
		}
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("Run kept going")
	}
	return nil
}

func TestRecreatedTopicIsFatalAndAppliesNothing(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, 1)
	_, runErr := r.runUntilExit(Store{RDB: r.rdb}, r.topicID)
	r.waitOwned(0)
	r.waitRecorded(map[int32]int64{0: r.produce(0, rep("D-1", 1), rep("D-1", 2), rep("D-1", 3))})

	adm := kadm.NewClient(r.producer)
	if _, err := adm.DeleteTopic(ctx, position.Topic); err != nil {
		t.Fatalf("delete topic: %v", err)
	}
	if _, err := adm.CreateTopic(ctx, 1, 1, nil, position.Topic); err != nil {
		t.Fatalf("create topic: %v", err)
	}
	r.producer.PurgeTopicsFromClient(position.Topic)
	newID, err := TopicID(ctx, r.producer)
	if err != nil || newID == r.topicID {
		t.Fatalf("recreated topic id = %q (%v), want a new id", newID, err)
	}
	r.produce(0, rep("D-1", 9))

	if err := waitExit(t, runErr); !strings.Contains(err.Error(), "recreated") {
		t.Errorf("Run error = %v, want the topic recreated", err)
	}
	if got := r.storedOffset(0); got != "2" {
		t.Errorf("stored offset = %s, want 2 from the old topic", got)
	}
	if got := r.driverSeq("D-1"); got != "3" {
		t.Errorf("seq = %s, want 3: nothing of the new topic applied", got)
	}
}

// The topic recreated between reading its id and the group client's first
// fetch: the fetched id differs from the claimed one.
func TestFetchedTopicIDOtherThanClaimedIsFatal(t *testing.T) {
	r := newRig(t, 1)
	r.produce(0, rep("D-1", 1))
	_, runErr := r.runUntilExit(Store{RDB: r.rdb}, "00000000-0000-0000-0000-000000000001")
	if err := waitExit(t, runErr); !strings.Contains(err.Error(), "recreated") {
		t.Errorf("Run error = %v, want the topic recreated", err)
	}
	if r.mr.Exists(DriverKey(testFleet, "D-1")) || r.storedOffset(0) != "-1" {
		t.Errorf("applied a record of a topic it did not claim: offset %q, want the claim's -1", r.storedOffset(0))
	}
}

func TestFailingFetchesBackOffAndReportNotReady(t *testing.T) {
	r := newRig(t, 1)
	var failing atomic.Bool
	var fetchesFailed atomic.Int32
	failing.Store(true)
	r.cluster.ControlKey(int16(kmsg.Fetch), func(kr kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		if !failing.Load() {
			return nil, nil, false
		}
		req := kr.(*kmsg.FetchRequest)
		resp := req.ResponseKind().(*kmsg.FetchResponse)
		for _, rt := range req.Topics {
			st := kmsg.NewFetchResponseTopic()
			st.Topic = rt.Topic
			st.TopicID = rt.TopicID
			for _, rp := range rt.Partitions {
				sp := kmsg.NewFetchResponseTopicPartition()
				sp.Partition = rp.Partition
				sp.ErrorCode = kerr.TopicAuthorizationFailed.Code
				st.Partitions = append(st.Partitions, sp)
			}
			resp.Topics = append(resp.Topics, st)
		}
		fetchesFailed.Add(1)
		return resp, nil, true
	})
	c, stop := r.run(Store{RDB: r.rdb})
	r.waitOwned(0)
	waitFor(t, 10*time.Second, func() bool { return c.Ready(context.Background()) != nil }, "readiness to fail")
	before := fetchesFailed.Load()
	time.Sleep(3 * time.Second)
	if n := fetchesFailed.Load() - before; n > 6 {
		t.Errorf("%d failing fetches in 3s, want the poll loop to back off", n)
	}

	failing.Store(false)
	r.waitRecorded(map[int32]int64{0: r.produce(0, rep("D-1", 1))})
	if err := c.Ready(context.Background()); err != nil {
		t.Errorf("not ready after fetches recovered: %v", err)
	}
	stop()
}

// A member bound to another incarnation of the topic claimed Redis.
func TestRedisBoundToAnotherTopicWhileRunningIsFatal(t *testing.T) {
	r := newRig(t, 1)
	c, runErr := r.runUntilExit(Store{RDB: r.rdb}, r.topicID, checkEvery(50*time.Millisecond))
	r.waitOwned(0)
	r.waitRecorded(map[int32]int64{0: r.produce(0, rep("D-1", 1))})
	if err := c.Ready(context.Background()); err != nil {
		t.Fatalf("not ready: %v", err)
	}
	if err := r.mr.Set(TopicKey, "another-incarnation"); err != nil {
		t.Fatal(err)
	}
	if err := waitExit(t, runErr); !strings.Contains(err.Error(), "another incarnation") {
		t.Errorf("Run error = %v, want redis bound to another incarnation", err)
	}
}

func TestNotReadyBeforeRun(t *testing.T) {
	if err := (&Consumer{}).Ready(context.Background()); err == nil {
		t.Error("ready before Run started")
	}
}
