package nats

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

func newNATSClient(cfg Config) (*Client, error) {
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}

	if cfg.NKeySeed == "" {
		cfg.NKeySeed = bootstrapSeed
	}

	kp, err := nkeys.ParseDecoratedNKey([]byte(cfg.NKeySeed))
	if err != nil {
		return nil, errors.New("")
	}
	defer kp.Wipe()

	cfg.NKeySeed = ""

	pub, err := kp.PublicKey()
	if err != nil {
		return nil, err
	}

	if !nkeys.IsValidPublicUserKey(pub) {
		return nil, errors.New("nats: Not a valid nkey user seed")
	}

	var opts []nats.Option

	opts = append(opts, nats.Nkey(pub, func(nonce []byte) ([]byte, error) { return kp.Sign(nonce) }))

	if strings.Contains(cfg.URL, "tls://") {
		opts = append(opts, nats.Secure(&tls.Config{MinVersion: tls.VersionTLS12}))
	}

	opts = append(opts, nats.Name(cfg.Name))
	opts = append(opts, nats.Timeout(cfg.Timeout*time.Second))

	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, err
	}

	js, err := nc.JetStream()
	if err != nil {
		_ = nc.Drain()
		return nil, err
	}

	return &Client{
		nc:     nc,
		js:     js,
		kvMap:  make(map[string]nats.KeyValue),
		objMap: make(map[string]nats.ObjectStore),
	}, nil
}

func InitializeTenantClient(cfg Config, user, pass string) (*Client, error) {
	bootstrap, err := newNATSClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to bootstrap: %w", err)
	}

	auth, err := newAuthentication(user, pass)
	if err != nil {
		if err := bootstrap.Close(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to create auth: %w", err)
	}

	if !auth.Exists(bootstrap) {
		return nil, fmt.Errorf("tenant not found")
	}

	tenantCfg, revision, err := auth.Load()
	if err != nil {
		if err := bootstrap.Close(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to load tenant config: %w", err)
	}

	if err := bootstrap.Close(); err != nil {
		return nil, err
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
		if err := tenantClient.Close(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to create auth: %w", err)
	}

	if !auth.Exists(tenantClient) {
		return nil, fmt.Errorf("client not found")
	}

	tenantClient.authenticated = true

	if err := auth.Update(tenantCfg, revision); err != nil {
		if err := tenantClient.Close(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to update auth: %w", err)
	}

	return tenantClient, nil
}

func (c *Client) Close() error {
	if err := c.nc.Drain(); err != nil {
		return err
	}
	c.nc.Close()
	return nil
}

// ----------------------------------------------------------------------------
// OBJECT STORE
// ----------------------------------------------------------------------------

// EnsureObjectStore crea (o abre) un bucket ObjectStore.
func (c *Client) EnsureObjectStore(cfg *nats.ObjectStoreConfig) error {
	if !c.authenticated {
		return errors.New("not authenticated")
	}

	if cfg == nil || cfg.Bucket == "" {
		return errors.New("bucket name required")
	}

	if cfg.TTL == 0 {
		cfg.TTL = time.Hour * 24 * 30 * 6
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

// SaveUploadedFile uploads the form file to a specific dst.
func (c *Client) SaveUploadedFile(bucket string, file *multipart.FileHeader, dst string) error {
	src, err := file.Open()
	if err != nil {
		return err
	}
	defer func(src multipart.File) {
		if err := src.Close(); err != nil {
			slog.Error("closing multipart file", slog.String("error", err.Error()))
		}
	}(src)

	_, err = c.objMap[bucket].Put(&nats.ObjectMeta{Name: dst}, src)
	return err
}

func (c *Client) ObjectInfo(bucket string, filename string) (*nats.ObjectInfo, error) {
	if c.objMap[bucket] == nil {
		return nil, errors.New("object store not initialised")
	}
	return c.objMap[bucket].GetInfo(filename)
}

func (c *Client) GetFile(bucket, name, file string) error {
	if c.objMap[bucket] == nil {
		return errors.New("object store not initialised")
	}
	return c.objMap[bucket].GetFile(name, file)
}

func (c *Client) GetBytes(bucket, name string) ([]byte, error) {
	if c.objMap[bucket] == nil {
		return nil, errors.New("object store not initialised")
	}
	return c.objMap[bucket].GetBytes(name)
}

// Put sube datos desde un io.Reader (no necesita archivo temporal).
func (c *Client) Put(bucket string, obj *nats.ObjectMeta, r io.Reader) (*nats.ObjectInfo, error) {
	if c.objMap[bucket] == nil {
		return nil, errors.New("object store not initialised")
	}
	return c.objMap[bucket].Put(obj, r)
}

// PutFile helper conveniente (mantiene compatibilidad anterior).
func (c *Client) PutFile(bucket, path string) (*nats.ObjectInfo, error) {
	if c.objMap[bucket] == nil {
		return nil, errors.New("object store not initialised")
	}
	return c.objMap[bucket].PutFile(path)
}

// Get obtiene un objeto y devuelve un reader.
func (c *Client) Get(bucket, name string) (io.ReadCloser, error) {
	if c.objMap[bucket] == nil {
		return nil, errors.New("object store not initialised")
	}
	return c.objMap[bucket].Get(name)
}

// GetToWriter escribe el objeto en w.
func (c *Client) GetToWriter(bucket, name string, w io.Writer) error {
	rc, err := c.Get(bucket, name)
	if err != nil {
		return err
	}
	defer func(rc io.ReadCloser) {
		if err := rc.Close(); err != nil {
			slog.Error("closing reader", slog.String("error", err.Error()))
		}
	}(rc)
	_, err = io.Copy(w, rc)
	return err
}

// WatchObjects emite metadatos de cambios hasta que ctx se cancele.
func (c *Client) WatchObjects(ctx context.Context) (<-chan *nats.ObjectInfo, error) {
	if c.obj == nil {
		return nil, errors.newNATSClient("object store not initialised")
	}

	ow, err := c.obj.Watch()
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
// KEY–VALUE STORE
// ----------------------------------------------------------------------------

func (c *Client) EnsureKV(cfg *nats.KeyValueConfig) error {
	if !c.authenticated {
		return errors.New("not authenticated")
	}

	if cfg.Bucket == "" {
		return errors.New("bucket name required")
	}

	if cfg.TTL == 0 {
		cfg.TTL = time.Hour * 24 * 30 * 12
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
	if c.kvMap[bucket] == nil {
		return 0, errors.New("kv store not initialised")
	}
	return c.kvMap[bucket].Put(key, value)
}

func (c *Client) KVUpdate(bucket, key string, value []byte, rev uint64) (uint64, error) {
	if c.kvMap[bucket] == nil {
		return 0, errors.New("kv store not initialised")
	}
	return c.kvMap[bucket].Update(key, value, rev)
}

func (c *Client) KVGet(bucket, key string) ([]byte, error) {
	if c.kvMap[bucket] == nil {
		return nil, errors.New("kv store not initialised")
	}

	e, err := c.kvMap[bucket].Get(key)
	if err != nil {
		return nil, err
	}
	return e.Value(), nil
}

func (c *Client) WatchKV(ctx context.Context, key string) (<-chan nats.KeyValueEntry, error) {
	if c.kv == nil {
		return nil, errors.newNATSClient("kv store not initialised")
	}

	sub, err := c.kv.Watch(key)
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

func (c *Client) EnsureObjectStore(cfg *nats.ObjectStoreConfig) error {
	if cfg.Bucket == "" {
		return errors.newNATSClient("bucket name required")
	}

	obj, err := c.js.CreateObjectStore(cfg)
	if err != nil {
		obj, err = c.js.ObjectStore(cfg.Bucket)
	}
	if err != nil {
		return err
	}

	c.obj = obj
	return nil
}

func (c *Client) PutFile(name string) (*nats.ObjectInfo, error) {
	if c.obj == nil {
		return nil, errors.newNATSClient("object store not initialised")
	}
	return c.obj.PutFile(name)
}

func (c *Client) WatchObjects(ctx context.Context) (<-chan *nats.ObjectInfo, error) {
	if c.obj == nil {
		return nil, errors.newNATSClient("object store not initialised")
	}
	ch := make(chan *nats.ObjectInfo)
	go func() {
		defer close(ch)
		ow, err := c.obj.Watch()
		if err != nil {
			return
		}

		for update := range ow.Updates() {
			select {
			case ch <- update:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (c *Client) EnsureKV(cfg nats.KeyValueConfig) error {
	if cfg.Bucket == "" {
		return errors.newNATSClient("bucket name required")
	}

	kv, err := c.js.CreateKeyValue(&cfg)
	if err != nil {
		kv, err = c.js.KeyValue(cfg.Bucket)
	}
	if err != nil {
		return err
	}
	c.kv = kv
	return nil
}

func (c *Client) KVPut(key string, value []byte) (uint64, error) {
	if c.kv == nil {
		return 0, errors.newNATSClient("kv store not initialised")
	}
	return c.kv.Put(key, value)
}

func (c *Client) KVGet(key string) ([]byte, error) {
	if c.kv == nil {
		return nil, errors.newNATSClient("kv store not initialised")
	}
	e, err := c.kv.Get(key)
	if err != nil {
		return nil, err
	}
	return e.Value(), nil
}

func (c *Client) WatchKV(ctx context.Context, key string) (<-chan nats.KeyValueEntry, error) {
	if c.kv == nil {
		return nil, errors.newNATSClient("kv store not initialised")
	}

	sub, err := c.kv.Watch(key)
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
				if err := sub.Stop(); err != nil {
					slog.Error("closing chan watch kv", slog.String("error", err.Error()))
				}
				return
			}
		}
	}()
	return ch, nil
}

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
		defer watcher.Stop()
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
