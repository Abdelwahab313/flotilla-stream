package projector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Abdelwahab313/flotilla-stream/internal/position"
	"github.com/Abdelwahab313/flotilla-stream/internal/telemetry"
)

const (
	pollBatch = 500
	chunkSize = 100
	// The poll returns at least this often so an idle member still checks
	// Redis for lost writes.
	pollWait = time.Second
)

type Projection interface {
	ApplyChunk(ctx context.Context, partition int32, token int64, topicID string, expected, last int64, ups []Update) (ChunkResult, error)
	Claim(ctx context.Context, token int64, topicID string, assign bool, partitions []int32) (map[int32]Claim, bool, error)
	Owned(ctx context.Context, partitions []int32) (topicID string, owners, offsets map[int32]int64, err error)
	SetRebuilding(ctx context.Context, partition int32, until int64) error
	ClearRebuilding(ctx context.Context, partition int32) error
}

// TopicID reads the ID of the position.reported topic.
func TopicID(ctx context.Context, cl *kgo.Client) (string, error) {
	tds, err := kadm.NewClient(cl).ListTopics(ctx, position.Topic)
	if err != nil {
		return "", fmt.Errorf("describe %s: %w", position.Topic, err)
	}
	td, ok := tds[position.Topic]
	if !ok || td.Err != nil {
		return "", fmt.Errorf("describe %s: %v", position.Topic, td.Err)
	}
	if td.ID == (kadm.TopicID{}) {
		return "", fmt.Errorf("describe %s: broker returned no topic id", position.Topic)
	}
	return td.ID.String(), nil
}

// Consumer drives a group client built with ClientOpts. It resumes each
// partition from the offset recorded in Redis, never from Kafka's commit,
// which it keeps only for lag.
type Consumer struct {
	Client      *kgo.Client
	Store       Projection
	Tracer      trace.Tracer
	RetryDelays []time.Duration
	// CheckEvery is how often owners and offsets in Redis are compared with
	// this member's; zero means one second.
	CheckEvery time.Duration
	// TopicID identifies the position.reported topic read; Redis state
	// recorded against another one is discarded.
	TopicID string

	skipped      int64
	unowned      int64
	fenced       atomic.Int64
	fetchFailing atomic.Bool
	started      atomic.Bool

	// mu guards everything below: the poll loop, the assign and offset-adjust
	// callbacks and the revoke callbacks run on different goroutines.
	mu        sync.Mutex
	groupCl   *kgo.Client
	gen       int64
	parts     map[int32]*partition
	lastCheck time.Time
}

// partition is what this member knows about one partition it owns.
type partition struct {
	token       int64 // group generation at assignment; fences older members in Redis
	fenced      bool
	recorded    int64 // the offset Redis holds for the partition; -1: none applied
	applied     int64 // highest offset applied by this process; -1: none
	replayUntil int64 // records at or below are applied without publishing
	kafkaNext   int64 // Kafka's committed offset; never moved back
	marker      int64 // value of the rebuilding marker in Redis; -1: none
	replayFrom  time.Time
	replayed    int64
}

// ClientOpts are the options the group client needs for this consumer.
func (c *Consumer) ClientOpts() []kgo.Opt {
	return []kgo.Opt{
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.OnPartitionsAssigned(c.assigned),
		kgo.AdjustFetchOffsetsFn(c.adjustOffsets),
		kgo.OnPartitionsRevoked(c.dropPartitions),
		kgo.OnPartitionsLost(c.dropPartitions),
	}
}

// Ready fails until Run starts, while a later generation owns one of this
// member's partitions in Redis, or while polls return only fetch errors.
func (c *Consumer) Ready(context.Context) error {
	if !c.started.Load() {
		return errors.New("not consuming yet")
	}
	if n := c.fenced.Load(); n > 0 {
		return fmt.Errorf("%d partitions fenced by a later generation", n)
	}
	if c.fetchFailing.Load() {
		return errors.New("fetches failing")
	}
	return nil
}

var errStopped = errors.New("stopped")

// Run returns nil on shutdown and an error when a record cannot be applied or
// committed after its retries, or when the topic was recreated; in all cases
// nothing past the last applied chunk is recorded, so a restart redelivers it.
func (c *Consumer) Run(ctx context.Context) error {
	c.started.Store(true)
	for {
		if err := c.pollOnce(ctx); err != nil {
			if errors.Is(err, errStopped) {
				return nil
			}
			return err
		}
		if !c.fetchFailing.Load() {
			continue
		}
		t := time.NewTimer(pollWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// assigned runs before adjustOffsets in the same session. The generation it
// reads is the one just synced: the next join waits for the offset fetch.
func (c *Consumer) assigned(_ context.Context, cl *kgo.Client, _ map[string][]int32) {
	_, gen := cl.GroupMetadata()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.groupCl = cl
	c.gen = int64(gen)
}

// adjustOffsets claims each assigned partition in Redis for this generation
// and starts it after the offset Redis recorded, or at the log start. It waits
// for Redis and Kafka rather than failing: an error here makes the client
// treat the group session as lost and rejoin, while waiting keeps heartbeats
// going, and the context ends when the session starts revoking.
func (c *Consumer) adjustOffsets(ctx context.Context, offsets map[string]map[int32]kgo.Offset) (map[string]map[int32]kgo.Offset, error) {
	assigned := offsets[position.Topic]
	if len(assigned) == 0 {
		return offsets, nil
	}
	ids := make([]int32, 0, len(assigned))
	for p := range assigned {
		ids = append(ids, p)
	}
	c.mu.Lock()
	cl, token := c.groupCl, c.gen
	c.mu.Unlock()

	var ends kadm.ListedOffsets
	if err := c.retry(ctx, false, "list end offsets", func() (err error) {
		ends, err = endOffsets(ctx, cl)
		return err
	}); err != nil {
		return nil, err
	}
	var claims map[int32]Claim
	var reset bool
	if err := c.retry(ctx, false, "claim partitions", func() (err error) {
		claims, reset, err = c.Store.Claim(ctx, token, c.TopicID, true, ids)
		return err
	}); err != nil {
		return nil, err
	}
	if reset {
		slog.Warn("redis held state of another topic; discarded it, positions included", "topic_id", c.TopicID)
	}

	states := make(map[int32]*partition, len(ids))
	for _, p := range ids {
		cm := claims[p]
		if cm.PrevOwner > token {
			slog.Warn("partition owned in redis by a higher generation; taken over at assignment (the consumer group was likely recreated)",
				"partition", p, "previous_owner", cm.PrevOwner, "token", token)
		}
		committed := assigned[p].EpochOffset().Offset
		st := &partition{token: token, recorded: cm.Stored, applied: -1, replayUntil: -1, kafkaNext: max(committed, 0), marker: cm.Rebuilding}
		states[p] = st
		if cm.Stored < 0 {
			assigned[p] = kgo.NewOffset().AtStart()
			// Everything readable now was published before Redis lost it.
			if end, ok := ends.Lookup(position.Topic, p); ok {
				st.replayUntil = end.Offset - 1
			}
		} else {
			assigned[p] = kgo.NewOffset().At(cm.Stored + 1).WithEpoch(-1)
		}
		// The Kafka commit follows the chunk that recorded it, so a commit past
		// the stored offset means Redis lost writes that were published.
		st.replayUntil = max(st.replayUntil, committed-1, cm.Rebuilding)
		if cm.Rebuilding >= 0 {
			st.replayFrom = time.Now()
		}
		if err := c.syncMarker(ctx, ctx, false, p, st); err != nil {
			return nil, err
		}
		slog.Info("partition assigned", "partition", p, "token", token, "stored_offset", cm.Stored, "kafka_committed", committed, "replay_until", st.replayUntil)
	}
	// A partition paused when this member was fenced on it is ours again.
	cl.ResumeFetchPartitions(map[string][]int32{position.Topic: ids})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parts == nil {
		c.parts = make(map[int32]*partition)
	}
	for p, st := range states {
		if old := c.parts[p]; old != nil && old.fenced {
			c.fenced.Add(-1)
		}
		c.parts[p] = st
	}
	return offsets, nil
}

func endOffsets(ctx context.Context, cl *kgo.Client) (kadm.ListedOffsets, error) {
	ends, err := kadm.NewClient(cl).ListCommittedOffsets(ctx, position.Topic)
	if err == nil {
		err = ends.Error()
	}
	return ends, err
}

func (c *Consumer) dropPartitions(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range lost[position.Topic] {
		if st := c.parts[p]; st != nil && st.fenced {
			c.fenced.Add(-1)
		}
		delete(c.parts, p)
	}
}

func (c *Consumer) pollOnce(ctx context.Context) error {
	pctx, cancel := context.WithTimeout(ctx, pollWait)
	fetches := c.Client.PollRecords(pctx, pollBatch)
	cancel()
	// Without this on every path, Close blocks forever leaving the group.
	defer c.Client.AllowRebalance()
	if ctx.Err() != nil || fetches.IsClientClosed() {
		return errStopped
	}
	// An empty wake does not hold rebalances off, so nothing below may rewind;
	// records and a timed-out poll both do.
	if len(fetches) == 0 {
		return nil
	}
	// The client never adopts the new ID of a recreated topic, so it can only
	// be consumed again by a new client; a restart also binds Redis to it.
	recreated := false
	fetched := "unknown"
	fetches.EachTopic(func(t kgo.FetchTopic) {
		if id := kadm.TopicID(t.TopicID).String(); t.Topic == position.Topic && t.TopicID != ([16]byte{}) && id != c.TopicID {
			recreated, fetched = true, id
		}
	})
	failed := 0
	fetches.EachError(func(topic string, partition int32, err error) {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
		case errors.Is(err, kerr.UnknownTopicID):
			recreated = true
		default:
			failed++
			slog.Warn("fetch error", "topic", topic, "partition", partition, "err", err)
		}
	})
	if recreated {
		return fmt.Errorf("topic %s was deleted or recreated: bound to id %s, fetched id %s; exiting so a restart consumes the current topic", position.Topic, c.TopicID, fetched)
	}
	records := fetches.Records()
	c.fetchFailing.Store(failed > 0 && len(records) == 0)

	c.mu.Lock()
	defer c.mu.Unlock()
	// A polled batch is finished on shutdown unless it is stuck retrying.
	work := context.WithoutCancel(ctx)
	rewound, err := c.checkStored(ctx, work)
	if err != nil {
		return err
	}

	if len(records) == 0 {
		return nil
	}
	var order []int32
	byPart := make(map[int32][]*kgo.Record)
	for _, rec := range records {
		if rewound[rec.Partition] {
			continue
		}
		if _, ok := byPart[rec.Partition]; !ok {
			order = append(order, rec.Partition)
		}
		byPart[rec.Partition] = append(byPart[rec.Partition], rec)
	}

	var commit []*kgo.Record
	for _, p := range order {
		recs := byPart[p]
		st := c.parts[p]
		if st == nil {
			c.unowned += int64(len(recs))
			slog.Warn("skipping records of a partition that was never set up", "partition", p, "records", len(recs), "unowned_total", c.unowned)
			continue
		}
		if st.fenced {
			continue
		}
		done, err := c.applyPartition(ctx, work, p, st, recs)
		if err != nil {
			return err
		}
		if last := recs[len(recs)-1]; done && last.Offset+1 > st.kafkaNext {
			commit = append(commit, last)
		}
	}
	if len(commit) == 0 {
		return nil
	}
	// The commit bounds what a later owner may republish after a Redis
	// rollback, so it is not skipped.
	if err := c.retry(ctx, true, "kafka commit", func() error {
		cctx, cancel := context.WithTimeout(work, 10*time.Second)
		defer cancel()
		return c.Client.CommitRecords(cctx, commit...)
	}); err != nil {
		return err
	}
	for _, rec := range commit {
		if st := c.parts[rec.Partition]; st != nil {
			st.kafkaNext = rec.Offset + 1
		}
	}
	return nil
}

// applyPartition applies one partition's records chunk by chunk and reports
// whether all of them are recorded in Redis.
func (c *Consumer) applyPartition(stop, work context.Context, p int32, st *partition, recs []*kgo.Record) (bool, error) {
	for start := 0; start < len(recs); start += chunkSize {
		chunk := recs[start:min(start+chunkSize, len(recs))]
		last := chunk[len(chunk)-1].Offset
		res, silent, err := c.applyChunk(stop, work, p, st, chunk)
		if err != nil {
			return false, err
		}
		switch res.Outcome {
		case Applied, Already:
			st.replayed += int64(silent)
			st.applied = max(st.applied, last)
			st.recorded = last
			if err := c.syncMarker(stop, work, true, p, st); err != nil {
				return false, err
			}
		case Fenced:
			if res.Value < 0 {
				return false, c.errOtherTopic()
			}
			c.fence(p, st, res.Value)
			return false, nil
		case Lost:
			return false, c.rewind(stop, work, p, st, res.Value)
		}
	}
	return true, nil
}

func (c *Consumer) applyChunk(stop, work context.Context, p int32, st *partition, chunk []*kgo.Record) (ChunkResult, int, error) {
	ups := make([]Update, 0, len(chunk))
	spans := make([]trace.Span, 0, len(chunk))
	silent := 0
	for _, rec := range chunk {
		ctx := otel.GetTextMapPropagator().Extract(work, telemetry.RecordCarrier{R: rec})
		ctx, span := c.Tracer.Start(ctx, "projector.apply", trace.WithSpanKind(trace.SpanKindConsumer),
			trace.WithAttributes(
				attribute.String("messaging.destination.name", rec.Topic),
				attribute.Int("messaging.kafka.partition", int(rec.Partition)),
				attribute.Int64("messaging.kafka.offset", rec.Offset),
			))
		var r position.Reported
		err := json.Unmarshal(rec.Value, &r)
		if err == nil {
			err = r.Validate()
		}
		if err != nil {
			c.skipped++
			slog.Warn("skipping invalid record", "partition", rec.Partition, "offset", rec.Offset, "skipped_total", c.skipped, "err", err)
			span.SetStatus(codes.Error, "invalid")
			span.End()
			continue
		}
		carrier := propagation.MapCarrier{}
		otel.GetTextMapPropagator().Inject(ctx, carrier)
		publish := rec.Offset > st.replayUntil
		if !publish {
			silent++
		}
		span.SetAttributes(attribute.String("driver.id", r.DriverID), attribute.Int64("position.seq", r.Seq))
		ups = append(ups, Update{R: r, Trace: carrier, Publish: publish})
		spans = append(spans, span)
	}
	last := chunk[len(chunk)-1].Offset
	var res ChunkResult
	err := c.retry(stop, true, "apply chunk", func() (err error) {
		res, err = c.Store.ApplyChunk(work, p, st.token, c.TopicID, st.recorded, last, ups)
		return err
	}, "partition", p, "offset", last)
	for i, span := range spans {
		switch {
		case err != nil:
			span.RecordError(err)
			span.SetStatus(codes.Error, "apply")
		case res.Outcome == Applied:
			span.SetAttributes(attribute.Bool("position.accepted", res.Accepted[i]), attribute.Bool("position.published", res.Accepted[i] && ups[i].Publish))
		}
		span.End()
	}
	return res, silent, err
}

// checkStored compares, at most once per CheckEvery, the topic, owner and
// offset in Redis with this member's, so a partition that receives nothing
// still notices a wipe or a restore. It returns the partitions it rewound.
func (c *Consumer) checkStored(stop, work context.Context) (map[int32]bool, error) {
	every := c.CheckEvery
	if every <= 0 {
		every = time.Second
	}
	if time.Since(c.lastCheck) < every {
		return nil, nil
	}
	c.lastCheck = time.Now()
	var ids []int32
	for p, st := range c.parts {
		if !st.fenced {
			ids = append(ids, p)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	topic, owners, offs, err := c.Store.Owned(work, ids)
	if err != nil {
		slog.Warn("owner and offset check failed", "err", err)
		return nil, nil
	}
	var rewound map[int32]bool
	for _, p := range ids {
		st := c.parts[p]
		owner, hasOwner := owners[p]
		stored, hasStored := offs[p]
		if !hasStored {
			stored = -1
		}
		switch {
		case topic != "" && topic != c.TopicID:
			return nil, c.errOtherTopic()
		case hasOwner && owner > st.token:
			c.fence(p, st, owner)
		case topic == "" || !hasOwner || owner < st.token || !hasStored || stored != st.recorded:
			if err := c.rewind(stop, work, p, st, stored); err != nil {
				return nil, err
			}
			if rewound == nil {
				rewound = make(map[int32]bool)
			}
			rewound[p] = true
		}
	}
	return rewound, nil
}

// errOtherTopic: a member bound to another incarnation of the topic claimed
// Redis. Whichever of the two is stale fails its fetches and exits too.
func (c *Consumer) errOtherTopic() error {
	return fmt.Errorf("redis is bound to another incarnation of topic %s than id %s; exiting so a restart reads the current one", position.Topic, c.TopicID)
}

// fence stops applying a partition a later generation owns in Redis until the
// group gives it to this member again.
func (c *Consumer) fence(p int32, st *partition, owner int64) {
	if st.fenced {
		return
	}
	slog.Warn("partition owned in redis by a later generation; stopped applying it", "partition", p, "owner", owner, "token", st.token)
	st.fenced = true
	c.fenced.Add(1)
	c.Client.PauseFetchPartitions(map[string][]int32{position.Topic: {p}})
}

// rewind replays partition p after Redis lost writes. Everything this member
// applied or saw recorded, and anything another member may have published up
// to the log end, replays without publishing. The owner and the -1 floor are
// put back before replaying. The caller holds rebalances off, as SetOffsets
// requires; SetOffsets drops buffered fetches.
func (c *Consumer) rewind(stop, work context.Context, p int32, st *partition, stored int64) error {
	slog.Warn("redis lost writes; replaying from the log",
		"partition", p, "stored", stored, "recorded", st.recorded, "applied", st.applied)
	var ends kadm.ListedOffsets
	if err := c.retry(stop, true, "list end offsets", func() (err error) {
		ends, err = endOffsets(work, c.Client)
		return err
	}, "partition", p); err != nil {
		return err
	}
	st.replayUntil = max(st.replayUntil, st.applied, st.recorded)
	if end, ok := ends.Lookup(position.Topic, p); ok {
		st.replayUntil = max(st.replayUntil, end.Offset-1)
	}
	var claims map[int32]Claim
	if err := c.retry(stop, true, "claim partition", func() (err error) {
		claims, _, err = c.Store.Claim(work, st.token, c.TopicID, false, []int32{p})
		return err
	}, "partition", p); err != nil {
		return err
	}
	cm := claims[p]
	if cm.Fenced && cm.PrevOwner < 0 {
		return c.errOtherTopic()
	}
	if cm.Fenced {
		c.fence(p, st, cm.PrevOwner)
		return nil
	}
	st.recorded = cm.Stored
	// The loss may have taken the marker too.
	st.marker = cm.Rebuilding
	st.replayUntil = max(st.replayUntil, cm.Rebuilding)
	c.Client.SetOffsets(map[string]map[int32]kgo.EpochOffset{
		position.Topic: {p: {Epoch: -1, Offset: st.recorded + 1}},
	})
	return c.syncMarker(stop, work, true, p, st)
}

// syncMarker sets the partition's rebuilding marker while it replays and
// clears it once Redis has recorded every replayed offset.
func (c *Consumer) syncMarker(stop, work context.Context, bounded bool, p int32, st *partition) error {
	want := int64(-1)
	if st.replayUntil > st.recorded {
		want = st.replayUntil
	}
	if want == st.marker {
		return nil
	}
	if want >= 0 {
		if err := c.retry(stop, bounded, "set rebuilding", func() error { return c.Store.SetRebuilding(work, p, want) }, "partition", p); err != nil {
			return err
		}
		if st.marker < 0 {
			st.replayFrom = time.Now()
			st.replayed = 0
			slog.Info("rebuild started", "partition", p, "from_offset", st.recorded+1, "replay_until", want)
		}
		st.marker = want
		return nil
	}
	if err := c.retry(stop, bounded, "clear rebuilding", func() error { return c.Store.ClearRebuilding(work, p) }, "partition", p); err != nil {
		return err
	}
	slog.Info("rebuild finished", "partition", p, "replay_until", st.marker, "records_replayed", st.replayed, "duration", time.Since(st.replayFrom))
	st.marker = -1
	return nil
}

// retry runs fn until it succeeds. Bounded, it gives up after
// len(c.RetryDelays) retries, waiting those delays; otherwise it backs off
// from 100 ms to 5 s until stop ends. Only the first failure of a streak is
// logged.
func (c *Consumer) retry(stop context.Context, bounded bool, op string, fn func() error, attrs ...any) error {
	delay := 100 * time.Millisecond
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if bounded && attempt >= len(c.RetryDelays) {
			return fmt.Errorf("%s %v after %d attempts: %w", op, attrs, attempt+1, err)
		}
		if attempt == 0 {
			slog.Warn(op+" failed, retrying", append(attrs, "err", err)...)
		}
		switch {
		case bounded:
			delay = c.RetryDelays[attempt]
		case attempt > 0:
			delay = min(2*delay, 5*time.Second)
		}
		t := time.NewTimer(delay)
		select {
		case <-stop.Done():
			t.Stop()
			return errStopped
		case <-t.C:
		}
	}
}
