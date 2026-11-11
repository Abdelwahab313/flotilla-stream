package projector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Abdelwahab313/flotilla-stream/internal/position"
)

const (
	// OffsetsKey holds, per partition of position.reported, the highest record
	// offset whose effects are in Redis; -1 once claimed with none applied.
	// A missing field therefore always means Redis lost data.
	OffsetsKey = "projector:offsets"
	// OwnerKey holds, per partition, the consumer group generation of the
	// member allowed to write it. It only rises.
	OwnerKey = "projector:owner"
	// RebuildingKey holds, per partition being replayed, the offset up to which
	// replayed records are applied without publishing.
	RebuildingKey = "projector:rebuilding"
	// TopicKey holds the ID of the position.reported topic the offsets belong
	// to; offsets of another topic incarnation mean nothing.
	TopicKey = "projector:topic"
)

// chunkScript applies a run of one partition's records and moves the
// partition's offset in the same script, so any state Redis keeps after a
// crash or restore has an offset that matches it.
//
// KEYS: owner, offsets, topic, then a driver hash and fleet geo set per record.
// ARGV: partition, token, expected stored offset, chunk's last offset, topic
// ID, then per record: seq, lat, lon, device_ts, ingest_ts, event_id,
// driver_id, channel, update, publish.
// Reply: {0, accepted per record...} applied, {1} already applied,
// {2, owner or -1 for another topic} fenced, {3, stored or -1} Redis lost
// writes.
//
// Within a record GEOADD runs before HSET because Redis does not roll a
// script back: if the geo index refuses the point, the record's hash and the
// chunk's offset stay as they were.
var chunkScript = redis.NewScript(`
local p = ARGV[1]
local token = tonumber(ARGV[2])
local topic = redis.call('GET', KEYS[3])
if topic and topic ~= ARGV[5] then
  return {2, -1}
end
local owner = redis.call('HGET', KEYS[1], p)
if owner and tonumber(owner) > token then
  return {2, tonumber(owner)}
end
local stored = redis.call('HGET', KEYS[2], p)
if not topic or not owner or tonumber(owner) < token then
  return {3, tonumber(stored or '-1')}
end
if stored and tonumber(stored) == tonumber(ARGV[4]) then
  return {1}
end
if not stored or tonumber(stored) ~= tonumber(ARGV[3]) then
  return {3, tonumber(stored or '-1')}
end
local out = {0}
for i = 0, (#KEYS - 3) / 2 - 1 do
  local dk, gk = KEYS[4 + 2 * i], KEYS[5 + 2 * i]
  local a = 5 + 10 * i
  local cur = redis.call('HGET', dk, 'seq')
  if cur and tonumber(cur) >= tonumber(ARGV[a + 1]) then
    out[#out + 1] = 0
  else
    redis.call('GEOADD', gk, ARGV[a + 3], ARGV[a + 2], ARGV[a + 7])
    redis.call('HSET', dk, 'seq', ARGV[a + 1], 'lat', ARGV[a + 2], 'lon', ARGV[a + 3], 'device_ts', ARGV[a + 4], 'ingest_ts', ARGV[a + 5], 'event_id', ARGV[a + 6])
    if ARGV[a + 10] == '1' then
      redis.call('PUBLISH', ARGV[a + 8], ARGV[a + 9])
    end
    out[#out + 1] = 1
  end
end
redis.call('HSET', KEYS[2], p, ARGV[4])
return out
`)

// claimScript takes partitions for a token and puts an explicit -1 where no
// offset is stored. State recorded against another topic, positions included,
// is deleted first: a recreated log may hold lower seqs or fewer drivers.
// KEYS walks the keyspace once per topic recreate.
// At assignment (Kafka has just given the partitions to this generation) it
// overwrites any owner, since a recreated group restarts its generations at 1.
// Otherwise (a rewind) an owner above the token fences the caller, and a
// topic other than the caller's fences every partition.
// KEYS: owner, offsets, rebuilding, topic. ARGV: token, topic ID, assign (1/0),
// partitions...
// Reply: topic reset (0/1), then per partition: fenced (0/1), previous owner
// or -1, stored offset, rebuilding bound or -1.
var claimScript = redis.NewScript(`
local token = tonumber(ARGV[1])
local assign = ARGV[3] == '1'
local out = {0}
local topic = redis.call('GET', KEYS[4])
if topic ~= ARGV[2] then
  if topic and not assign then
    for i = 4, #ARGV do
      for _, v in ipairs({1, -1, -1, -1}) do out[#out + 1] = v end
    end
    return out
  end
  if topic then
    out[1] = 1
    for _, pat in ipairs({'fleet:{*}:driver:*', 'fleet:{*}:drivers:geo'}) do
      for _, k in ipairs(redis.call('KEYS', pat)) do redis.call('UNLINK', k) end
    end
  end
  redis.call('DEL', KEYS[1], KEYS[2], KEYS[3])
  redis.call('SET', KEYS[4], ARGV[2])
end
for i = 4, #ARGV do
  local p = ARGV[i]
  local owner = tonumber(redis.call('HGET', KEYS[1], p) or '-1')
  if owner > token and not assign then
    for _, v in ipairs({1, owner, -1, -1}) do out[#out + 1] = v end
  else
    redis.call('HSET', KEYS[1], p, ARGV[1])
    redis.call('HSETNX', KEYS[2], p, '-1')
    local stored = tonumber(redis.call('HGET', KEYS[2], p))
    local m = redis.call('HGET', KEYS[3], p)
    for _, v in ipairs({0, owner, stored, tonumber(m or '-1')}) do out[#out + 1] = v end
  end
end
return out
`)

func DriverKey(fleetID, driverID string) string { return "fleet:{" + fleetID + "}:driver:" + driverID }

func GeoKey(fleetID string) string { return "fleet:{" + fleetID + "}:drivers:geo" }

type Store struct {
	RDB redis.Cmdable
}

// Update is one valid record of a chunk.
type Update struct {
	R       position.Reported
	Trace   map[string]string
	Publish bool
}

type Outcome int

const (
	Applied Outcome = iota
	// Already: the stored offset equals the chunk's last offset, so an earlier
	// attempt ran and only its reply was lost.
	Already
	// Fenced: a member of a later generation owns the partition.
	Fenced
	// Lost: the owner or the stored offset is not what this member left, so
	// Redis lost writes.
	Lost
)

type ChunkResult struct {
	Outcome  Outcome
	Value    int64 // Fenced: the owner; Lost: the stored offset, -1 when missing
	Accepted []bool
}

// ApplyChunk projects a run of one partition's records and records last as
// the partition's offset, in one script.
//
// Idempotency rule: the newest device sequence per driver wins; the script
// compares each record's seq with the stored one and writes hash and geo
// index only when it is strictly greater, so a duplicate or older redelivery
// changes nothing. The chunk runs only if the caller owns the partition
// (token) and the stored offset is the one the caller expects; a chunk whose
// offset is already stored is not re-run. An accepted record is published
// only when its Publish flag is set: the consumer clears it for records at or
// below the partition's replay bound (applied, and so published, before Redis
// lost them), so a replay never republishes an old position. Device session
// (decision 4) is not part of the comparison until R1.
func (s Store) ApplyChunk(ctx context.Context, partition int32, token int64, topicID string, expected, last int64, ups []Update) (ChunkResult, error) {
	keys := make([]string, 0, 3+2*len(ups))
	keys = append(keys, OwnerKey, OffsetsKey, TopicKey)
	args := make([]any, 0, 5+10*len(ups))
	args = append(args, strconv.FormatInt(int64(partition), 10), strconv.FormatInt(token, 10),
		strconv.FormatInt(expected, 10), strconv.FormatInt(last, 10), topicID)
	for _, u := range ups {
		r := u.R
		var update []byte
		pub := "0"
		if u.Publish {
			var err error
			update, err = json.Marshal(position.Update{DriverID: r.DriverID, Seq: r.Seq, Lat: r.Lat, Lon: r.Lon, Trace: u.Trace})
			if err != nil {
				return ChunkResult{}, fmt.Errorf("encode update %s: %w", r.DriverID, err)
			}
			pub = "1"
		}
		keys = append(keys, DriverKey(r.FleetID, r.DriverID), GeoKey(r.FleetID))
		args = append(args,
			strconv.FormatInt(r.Seq, 10),
			strconv.FormatFloat(r.Lat, 'f', -1, 64),
			strconv.FormatFloat(r.Lon, 'f', -1, 64),
			r.DeviceTime.UTC().Format(time.RFC3339Nano),
			r.IngestTime.UTC().Format(time.RFC3339Nano),
			r.EventID,
			r.DriverID,
			position.UpdatesChannel(r.FleetID),
			update,
			pub,
		)
	}
	res, err := chunkScript.Run(ctx, s.RDB, keys, args...).Int64Slice()
	if err != nil {
		return ChunkResult{}, fmt.Errorf("apply partition %d up to offset %d: %w", partition, last, err)
	}
	if len(res) == 0 {
		return ChunkResult{}, fmt.Errorf("apply partition %d: empty reply", partition)
	}
	switch out := Outcome(res[0]); out {
	case Applied:
		if len(res) != 1+len(ups) {
			return ChunkResult{}, fmt.Errorf("apply partition %d: reply %v for %d records", partition, res, len(ups))
		}
		acc := make([]bool, len(ups))
		for i := range acc {
			acc[i] = res[1+i] == 1
		}
		return ChunkResult{Outcome: Applied, Accepted: acc}, nil
	case Already:
		return ChunkResult{Outcome: Already}, nil
	case Fenced, Lost:
		if len(res) != 2 {
			return ChunkResult{}, fmt.Errorf("apply partition %d: reply %v", partition, res)
		}
		return ChunkResult{Outcome: out, Value: res[1]}, nil
	default:
		return ChunkResult{}, fmt.Errorf("apply partition %d: reply %v", partition, res)
	}
}

type Claim struct {
	Fenced     bool
	PrevOwner  int64 // -1: none, or another topic's state
	Stored     int64 // -1: nothing applied
	Rebuilding int64 // -1: no marker
}

// Claim takes the partitions for token on topic topicID; see claimScript for
// when it fences. topicReset reports that state of another topic was deleted.
func (s Store) Claim(ctx context.Context, token int64, topicID string, assign bool, partitions []int32) (claims map[int32]Claim, topicReset bool, err error) {
	mode := "0"
	if assign {
		mode = "1"
	}
	args := make([]any, 0, 3+len(partitions))
	args = append(args, strconv.FormatInt(token, 10), topicID, mode)
	for _, p := range partitions {
		args = append(args, strconv.FormatInt(int64(p), 10))
	}
	res, err := claimScript.Run(ctx, s.RDB, []string{OwnerKey, OffsetsKey, RebuildingKey, TopicKey}, args...).Int64Slice()
	if err != nil {
		return nil, false, fmt.Errorf("claim partitions %v: %w", partitions, err)
	}
	if len(res) != 1+4*len(partitions) {
		return nil, false, fmt.Errorf("claim partitions %v: reply %v", partitions, res)
	}
	claims = make(map[int32]Claim, len(partitions))
	for i, p := range partitions {
		v := res[1+4*i : 5+4*i]
		claims[p] = Claim{Fenced: v[0] == 1, PrevOwner: v[1], Stored: v[2], Rebuilding: v[3]}
	}
	return claims, res[0] == 1, nil
}

// Owned reads the topic ID and, for each partition, the owner token and the
// stored offset. Partitions with no value are absent from the maps; topicID is
// empty when none is stored.
func (s Store) Owned(ctx context.Context, partitions []int32) (topicID string, owners, offsets map[int32]int64, err error) {
	fields := make([]string, len(partitions))
	for i, p := range partitions {
		fields[i] = strconv.FormatInt(int64(p), 10)
	}
	pipe := s.RDB.Pipeline()
	tp := pipe.Get(ctx, TopicKey)
	own := pipe.HMGet(ctx, OwnerKey, fields...)
	offs := pipe.HMGet(ctx, OffsetsKey, fields...)
	_, _ = pipe.Exec(ctx)
	for _, cmd := range []redis.Cmder{tp, own, offs} {
		if err := cmd.Err(); err != nil && !errors.Is(err, redis.Nil) {
			return "", nil, nil, fmt.Errorf("read owners and offsets: %w", err)
		}
	}
	if owners, err = parseFields(partitions, own.Val()); err != nil {
		return "", nil, nil, err
	}
	if offsets, err = parseFields(partitions, offs.Val()); err != nil {
		return "", nil, nil, err
	}
	return tp.Val(), owners, offsets, nil
}

func parseFields(partitions []int32, vals []any) (map[int32]int64, error) {
	out := make(map[int32]int64, len(partitions))
	for i, v := range vals {
		str, ok := v.(string)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("partition %d: stored %q: %w", partitions[i], str, err)
		}
		out[partitions[i]] = n
	}
	return out, nil
}

// SetRebuilding marks a partition as replaying up to offset until.
func (s Store) SetRebuilding(ctx context.Context, partition int32, until int64) error {
	if err := s.RDB.HSet(ctx, RebuildingKey, strconv.FormatInt(int64(partition), 10), until).Err(); err != nil {
		return fmt.Errorf("set rebuilding partition %d: %w", partition, err)
	}
	return nil
}

func (s Store) ClearRebuilding(ctx context.Context, partition int32) error {
	if err := s.RDB.HDel(ctx, RebuildingKey, strconv.FormatInt(int64(partition), 10)).Err(); err != nil {
		return fmt.Errorf("clear rebuilding partition %d: %w", partition, err)
	}
	return nil
}
