package blob

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// NATS is a Store in a JetStream object store bucket: replicated with the
// cluster, so every node serves every file. Bind it once JetStream is up.
type NATS struct {
	Bucket string // default "blobs"

	mu  sync.RWMutex
	obs jetstream.ObjectStore
}

// Bind creates (or opens) the bucket.
func (n *NATS) Bind(ctx context.Context, js jetstream.JetStream) error {
	name := n.Bucket
	if name == "" {
		name = "blobs"
	}
	obs, err := js.CreateOrUpdateObjectStore(ctx, jetstream.ObjectStoreConfig{
		Bucket: name, Description: "Uploaded files", Storage: jetstream.FileStorage,
	})
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.obs = obs
	n.mu.Unlock()
	return nil
}

func (n *NATS) store() (jetstream.ObjectStore, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.obs == nil {
		return nil, errors.New("blob: NATS store not bound yet")
	}
	return n.obs, nil
}

const typeHeader = "Content-Type"

func (n *NATS) Put(ctx context.Context, key string, r io.Reader, info Info) error {
	obs, err := n.store()
	if err != nil {
		return err
	}
	_, err = obs.Put(ctx, jetstream.ObjectMeta{Name: key, Headers: nats.Header{typeHeader: []string{info.Type}}}, r)
	return err
}

type natsObject struct {
	jetstream.ObjectResult
	info Info
}

func (o natsObject) Info() Info { return o.info }

func (n *NATS) Open(ctx context.Context, key string) (Object, error) {
	obs, err := n.store()
	if err != nil {
		return nil, err
	}
	res, err := obs.Get(ctx, key)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	oi, err := res.Info()
	if err != nil {
		_ = res.Close()
		return nil, err
	}
	return natsObject{res, infoOf(oi)}, nil
}

func infoOf(oi *jetstream.ObjectInfo) Info {
	return Info{Size: int64(oi.Size), Type: oi.Headers.Get(typeHeader)} //nolint:gosec // sizes fit
}

func (n *NATS) Stat(ctx context.Context, key string) (Info, error) {
	obs, err := n.store()
	if err != nil {
		return Info{}, err
	}
	oi, err := obs.GetInfo(ctx, key)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	return infoOf(oi), nil
}

func (n *NATS) Delete(ctx context.Context, key string) error {
	obs, err := n.store()
	if err != nil {
		return err
	}
	if err := obs.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrObjectNotFound) {
		return err
	}
	return nil
}
