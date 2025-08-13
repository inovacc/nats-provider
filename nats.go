package natsprovider

import (
	"context"
	"crypto/tls"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

type StreamConfig = nats.StreamConfig
type KeyValueConfig = nats.KeyValueConfig
type ObjectStoreConfig = nats.ObjectStoreConfig

const (
	FileStorage   = nats.FileStorage
	S2Compression = nats.S2Compression
)

var ErrKeyNotFound = nats.ErrKeyNotFound

type Config struct {
	URL      string        `yaml:"natsUrl" mapstructure:"natsUrl" json:"natsUrl"`
	Name     string        `yaml:"name" mapstructure:"name" json:"name"`
	NKeySeed string        `yaml:"-" mapstructure:"-" json:"-"`
	Timeout  time.Duration `yaml:"timeout" mapstructure:"timeout" json:"timeout"`
	Username string        `yaml:"username" mapstructure:"username" json:"username"`
	Password string        `yaml:"password" mapstructure:"password" json:"password"`
}

type Client struct {
	authenticated bool
	nc            *nats.Conn
	js            nats.JetStreamContext
	kvMap         map[string]nats.KeyValue
	objMap        map[string]nats.ObjectStore
}

// NOTE: if you rely on a default seed elsewhere, define bootstrapSeed there and pass it in cfg.
// Keeping this fallback for backwards-compat, but you may remove it if undesired.
func newNATSClient(cfg Config) (*Client, error) {
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}

	// If using NKey auth, parse the seed (decorated or raw). If empty, this will fail unless you use other opts.
	if cfg.NKeySeed == "" {
		cfg.NKeySeed = bootstrapSeed // uncomment if you keep a package-level default
	}

	var opts []nats.Option

	if cfg.NKeySeed != "" {
		kp, err := nkeys.ParseDecoratedNKey([]byte(cfg.NKeySeed))
		if err != nil {
			return nil, fmt.Errorf("invalid nkey seed: %w", err)
		}
		defer kp.Wipe()

		cfg.NKeySeed = ""

		pub, err := kp.PublicKey()
		if err != nil {
			return nil, err
		}

		if !nkeys.IsValidPublicUserKey(pub) {
			return nil, errors.New("nats: not a valid nkey user seed")
		}

		opts = append(opts, nats.Nkey(pub, func(nonce []byte) ([]byte, error) { return kp.Sign(nonce) }))
	}

	// Basic TLS heuristic if using tls://
	if strings.Contains(cfg.URL, "tls://") {
		opts = append(opts, nats.Secure(&tls.Config{MinVersion: tls.VersionTLS12}))
	}

	if cfg.Name != "" {
		opts = append(opts, nats.Name(cfg.Name))
	}

	if cfg.Timeout > 0 {
		opts = append(opts, nats.Timeout(cfg.Timeout)) // cfg.Timeout is already a Duration
	}

	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, err
	}

	js, err := nc.JetStream()
	if err != nil {
		_ = nc.Drain()
		nc.Close()

		return nil, err
	}

	return &Client{
		nc:     nc,
		js:     js,
		kvMap:  make(map[string]nats.KeyValue),
		objMap: make(map[string]nats.ObjectStore),
	}, nil
}

// InitializeTenantClient establishes a bootstrap connection, loads tenant credentials, then connects to the tenant NATS.
// It also validates auth existence in bootstrap and tenant, and attempts to Update the auth record.
func InitializeTenantClient(cfg Config, user, pass string) (*Client, error) {
	bootstrap, err := newNATSClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to bootstrap: %w", err)
	}
	// Ensure cleanup on all paths after this point.
	defer func() {
		// If we return early (error before success), make sure bootstrap is closed.
		// If we succeed and already closed it, Close() is idempotent after Drain().
		_ = bootstrap.Close()
	}()

	auth, err := newAuthentication(user, pass)
	if err != nil {
		return nil, fmt.Errorf("failed to create auth: %w", err)
	}

	if !auth.Exists(bootstrap) {
		return nil, fmt.Errorf("tenant not found")
	}

	tenantCfg, revision, err := auth.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load tenant config: %w", err)
	}

	// Close bootstrap before connecting to tenant to avoid leaking connections.
	if err := bootstrap.Close(); err != nil {
		return nil, fmt.Errorf("closing bootstrap: %w", err)
	}

	tenantClient, err := newNATSClient(Config{
		URL:      tenantCfg.Nats.URL,
		Name:     tenantCfg.Nats.Name,
		NKeySeed: tenantCfg.Nats.NKeySeed,
		Timeout:  tenantCfg.Nats.Timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to tenant NATS: %w", err)
	}

	auth, err = newAuthentication(user, pass)
	if err != nil {
		_ = tenantClient.Close()
		return nil, fmt.Errorf("failed to create auth: %w", err)
	}

	if !auth.Exists(tenantClient) {
		_ = tenantClient.Close()
		return nil, fmt.Errorf("client not found")
	}

	tenantClient.authenticated = true

	if err := auth.Update(tenantCfg, revision); err != nil {
		_ = tenantClient.Close()
		return nil, fmt.Errorf("failed to update auth: %w", err)
	}

	return tenantClient, nil
}

func (c *Client) Close() error {
	if c.nc == nil {
		return nil
	}

	if err := c.nc.Drain(); err != nil {
		c.nc.Close()

		return err
	}

	c.nc.Close()

	return nil
}

// ----------------------------------------------------------------------------
// OBJECT STORE (multi-bucket via objMap)
// ----------------------------------------------------------------------------

// EnsureObjectStore creates (or opens) an ObjectStore bucket and caches it in objMap.
func (c *Client) EnsureObjectStore(cfg *nats.ObjectStoreConfig) error {
	if !c.authenticated {
		return errors.New("not authenticated")
	}

	if cfg == nil || cfg.Bucket == "" {
		return errors.New("bucket name required")
	}

	if cfg.TTL == 0 {
		cfg.TTL = 6 * 30 * 24 * time.Hour // ~6 months default
	}

	obj, err := c.js.CreateObjectStore(cfg)
	if err != nil {
		obj, err = c.js.ObjectStore(cfg.Bucket)
	}

	if err != nil {
		return err
	}

	c.objMap[cfg.Bucket] = obj

	return nil
}

// SaveUploadedFile uploads the form file to a specific dst in the given bucket.
func (c *Client) SaveUploadedFile(bucket string, file *multipart.FileHeader, dst string) error {
	obj := c.objMap[bucket]
	if obj == nil {
		return errors.New("object store not initialised")
	}

	src, err := file.Open()
	if err != nil {
		return err
	}
	defer func(src multipart.File) {
		if err := src.Close(); err != nil {
			slog.Error("closing multipart file", slog.String("error", err.Error()))
		}
	}(src)

	_, err = obj.Put(&nats.ObjectMeta{Name: dst}, src)

	return err
}

func (c *Client) ObjectInfo(bucket, filename string) (*nats.ObjectInfo, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	return obj.GetInfo(filename)
}

func (c *Client) GetFile(bucket, name, file string) error {
	obj := c.objMap[bucket]
	if obj == nil {
		return errors.New("object store not initialised")
	}

	return obj.GetFile(name, file)
}

func (c *Client) GetBytes(bucket, name string) ([]byte, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	return obj.GetBytes(name)
}

// Put uploads from an io.Reader (no temp file needed).
func (c *Client) Put(bucket string, meta *nats.ObjectMeta, r io.Reader) (*nats.ObjectInfo, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	return obj.Put(meta, r)
}

// PutFile convenience helper (kept for backwards compatibility).
func (c *Client) PutFile(bucket, path string) (*nats.ObjectInfo, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	return obj.PutFile(path)
}

// Get returns a reader for the object contents.
func (c *Client) Get(bucket, name string) (io.ReadCloser, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	return obj.Get(name)
}

// GetToWriter writes the object to w.
func (c *Client) GetToWriter(bucket, name string, w io.Writer) error {
	rc, err := c.Get(bucket, name)
	if err != nil {
		return err
	}
	defer func(rc io.ReadCloser) {
		if err := rc.Close(); err != nil {
			slog.Error("closing object reader", slog.String("error", err.Error()))
		}
	}(rc)

	_, err = io.Copy(w, rc)

	return err
}

// WatchObjects streams object metadata updates for a specific bucket until ctx is cancelled.
func (c *Client) WatchObjects(ctx context.Context, bucket string) (<-chan *nats.ObjectInfo, error) {
	obj := c.objMap[bucket]
	if obj == nil {
		return nil, errors.New("object store not initialised")
	}

	ow, err := obj.Watch()
	if err != nil {
		return nil, err
	}

	ch := make(chan *nats.ObjectInfo)

	go func() {
		defer close(ch)

		for {
			select {
			case upd, ok := <-ow.Updates():
				if !ok {
					return
				}

				ch <- upd
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

// ----------------------------------------------------------------------------
// KEY–VALUE STORE (multi-bucket via kvMap)
// ----------------------------------------------------------------------------

func (c *Client) EnsureKV(cfg *nats.KeyValueConfig) error {
	if !c.authenticated {
		return errors.New("not authenticated")
	}

	if cfg == nil || cfg.Bucket == "" {
		return errors.New("bucket name required")
	}

	if cfg.TTL == 0 {
		cfg.TTL = 12 * 30 * 24 * time.Hour // ~12 months default
	}

	kv, err := c.js.KeyValue(cfg.Bucket)
	if err != nil && errors.Is(err, nats.ErrBucketNotFound) {
		kv, err = c.js.CreateKeyValue(cfg)
	}

	if err != nil {
		return err
	}

	c.kvMap[cfg.Bucket] = kv

	return nil
}

func (c *Client) KVPut(bucket, key string, value []byte) (uint64, error) {
	kv := c.kvMap[bucket]
	if kv == nil {
		return 0, errors.New("kv store not initialised")
	}

	return kv.Put(key, value)
}

func (c *Client) KVUpdate(bucket, key string, value []byte, rev uint64) (uint64, error) {
	kv := c.kvMap[bucket]
	if kv == nil {
		return 0, errors.New("kv store not initialised")
	}

	return kv.Update(key, value, rev)
}

func (c *Client) KVGet(bucket, key string) ([]byte, error) {
	kv := c.kvMap[bucket]
	if kv == nil {
		return nil, errors.New("kv store not initialised")
	}

	e, err := kv.Get(key)
	if err != nil {
		return nil, err
	}

	return e.Value(), nil
}

func (c *Client) WatchKV(ctx context.Context, bucket, key string) (<-chan nats.KeyValueEntry, error) {
	kv := c.kvMap[bucket]
	if kv == nil {
		return nil, errors.New("kv store not initialised")
	}

	sub, err := kv.Watch(key)
	if err != nil {
		return nil, err
	}

	ch := make(chan nats.KeyValueEntry)

	go func() {
		defer close(ch)

		for {
			select {
			case e, ok := <-sub.Updates():
				if !ok {
					return
				}

				ch <- e
			case <-ctx.Done():
				_ = sub.Stop()
				return
			}
		}
	}()

	return ch, nil
}

// ----------------------------------------------------------------------------
// STREAMS & PUB/SUB
// ----------------------------------------------------------------------------

func (c *Client) EnsureStream(cfg *nats.StreamConfig) error {
	if !c.authenticated {
		return errors.New("not authenticated")
	}

	if cfg == nil || cfg.Name == "" {
		return errors.New("stream name required")
	}

	_, err := c.js.AddStream(cfg)
	if errors.Is(err, nats.ErrStreamNameAlreadyInUse) {
		return nil
	}

	return err
}

func (c *Client) Publish(subj string, data []byte) (nats.PubAckFuture, error) {
	return c.js.PublishAsync(subj, data)
}

func (c *Client) PublishMsg(m *nats.Msg) (nats.PubAckFuture, error) {
	return c.js.PublishMsgAsync(m)
}

func (c *Client) Subscribe(subj string, cb nats.MsgHandler, opts ...nats.SubOpt) (*nats.Subscription, error) {
	return c.js.Subscribe(subj, cb, opts...)
}

// ----------------------------------------------------------------------------
// REQUEST / REPLY
// ----------------------------------------------------------------------------

func (c *Client) Request(subj string, data []byte, timeout time.Duration) (*nats.Msg, error) {
	return c.nc.Request(subj, data, timeout)
}

func (c *Client) Reply(subj string, handler nats.MsgHandler) (*nats.Subscription, error) {
	return c.nc.Subscribe(subj, handler)
}

func (c *Client) GetJetstreamConn() nats.JetStreamContext {
	return c.js
}

// ----------------------------------------------------------------------------
// Helpers: CAS write + prefix watcher (bucket-agnostic)
// ----------------------------------------------------------------------------

// SafeWrite tries to write data into NATS KV with CAS retry logic.
func SafeWrite(kv nats.KeyValue, key string, modifyFn func(current []byte) ([]byte, error)) error {
	for attempt := 0; attempt < 3; attempt++ {
		entry, err := kv.Get(key)
		switch {
		case errors.Is(err, nats.ErrKeyNotFound):
			newData, modErr := modifyFn(nil)
			if modErr != nil {
				return modErr
			}

			_, err = kv.Create(key, newData)
			if err == nil {
				return nil
			}

			if errors.Is(err, nats.ErrKeyExists) {
				time.Sleep(50 * time.Millisecond)
				continue
			}

			return fmt.Errorf("failed to create key %q: %w", key, err)

		case err != nil:
			return fmt.Errorf("failed to get key %q: %w", key, err)
		}

		newData, modErr := modifyFn(entry.Value())
		if modErr != nil {
			return modErr
		}

		if _, err = kv.Update(key, newData, entry.Revision()); err == nil {
			return nil
		}

		if errors.Is(err, nats.ErrKeyExists) {
			time.Sleep(50 * time.Millisecond)
			continue
		}

		return fmt.Errorf("failed to update key %q: %w", key, err)
	}

	return fmt.Errorf("max retries reached for key %q", key)
}

// WatchAndSync watches a KV bucket prefix and runs syncFn on each update. Cancellable with ctx.
func WatchAndSync(ctx context.Context, kv nats.KeyValue, prefix string, syncFn func(key string, val []byte)) error {
	watcher, err := kv.Watch(fmt.Sprintf("%s>", prefix))
	if err != nil {
		return fmt.Errorf("unable to start KV watch: %w", err)
	}

	go func() {
		defer func(watcher nats.KeyWatcher) {
			_ = watcher.Stop()
		}(watcher)

		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-watcher.Updates():
				if !ok || update == nil || update.Value() == nil || update.Operation() == nats.KeyValueDelete {
					continue
				}

				syncFn(update.Key(), update.Value())
			}
		}
	}()

	return nil
}
