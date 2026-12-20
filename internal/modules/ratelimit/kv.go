package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aaronl1011/letterbox/internal/platform/limit"
)

// Bucket holds shared limiter state.
const Bucket = "ratelimit"

// KV keeps limiter state in a NATS KV bucket, so every node enforces one shared
// limit. Each check is a compare-and-set on the key's theoretical arrival time.
type KV struct {
	kv jetstream.KeyValue
}

// Open creates (or opens) the bucket. Entries expire after a day, which bounds the
// longest period a Rate may use.
func (l *KV) Open(ctx context.Context, js jetstream.JetStream) error {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: Bucket, Description: "rate limiter state", History: 1, TTL: 24 * time.Hour,
		Storage: jetstream.MemoryStorage,
	})
	if err != nil {
		return fmt.Errorf("ratelimit: %w", err)
	}
	l.kv = kv
	return nil
}

// Allow implements limit.Limiter.
func (l *KV) Allow(ctx context.Context, key string, r limit.Rate) (bool, time.Duration, error) {
	if l.kv == nil {
		return true, 0, nil // not started (e.g. during codegen)
	}
	sum := sha256.Sum256([]byte(key))
	k := hex.EncodeToString(sum[:16]) // KV keys allow a narrow alphabet
	for range 8 {
		var tat time.Time
		var rev uint64
		e, err := l.kv.Get(ctx, k)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
		case err != nil:
			return false, 0, err
		default:
			rev = e.Revision()
			if v := e.Value(); len(v) == 8 {
				tat = time.Unix(0, int64(binary.BigEndian.Uint64(v)))
			}
		}
		next, ok, retry := limit.GCRA(tat, time.Now(), r)
		if !ok {
			return false, retry, nil
		}
		val := binary.BigEndian.AppendUint64(nil, uint64(next.UnixNano()))
		if rev == 0 {
			_, err = l.kv.Create(ctx, k, val)
		} else {
			_, err = l.kv.Update(ctx, k, val, rev)
		}
		if err == nil {
			return true, 0, nil
		}
		if !isCASConflict(err) {
			return false, 0, err
		}
	}
	return false, 50 * time.Millisecond, nil // heavy contention on one key: treat as limited
}

func isCASConflict(err error) bool {
	var apiErr *jetstream.APIError
	return errors.Is(err, jetstream.ErrKeyExists) ||
		(errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence)
}
