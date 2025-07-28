package nats

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"pdfVenezuela/pkg/testutils"
)

const (
	tUsername    = "tuser"
	tPassword    = "tpass"
	tNatsSeed    = "SUACTWVGJROY3YGDMBT556I5SFYHQWJVMVWXIR6U7YILYAXBHAKOJ6ACSY"
	tBucket      = "bootstrap"
	tService     = "testService"
	tNatsName    = "test-client"
	tNatsTimeout = 5 * time.Second
)

func fillMockData(t *testing.T, cfg Config) {
	cfg.NKeySeed = tNatsSeed

	conn, err := newNATSClient(cfg)
	require.NoError(t, err)

	conn.authenticated = true // force flag

	err = conn.EnsureKV(&KeyValueConfig{
		Bucket: tBucket,
		TTL:    time.Hour * 24,
	})
	require.NoError(t, err)

	auth, err := newAuthentication(tUsername, tPassword)
	require.NoError(t, err)

	user := ServiceConfig{
		ServiceName: tService,
		Nats: Nats{
			URL:      cfg.URL,
			Name:     tNatsName,
			NKeySeed: cfg.NKeySeed,
			Timeout:  tNatsTimeout,
		},
	}

	if !auth.Exists(conn) {
		err = auth.Save(user.Bytes())
		require.NoError(t, err)
	}
}

func TestNew(t *testing.T) {
	natsContainer := testutils.StartNATSServer(t)

	cfg := Config{
		URL:      natsContainer.URL,
		Name:     tNatsName,
		NKeySeed: string(bootstrapSeed),
		Timeout:  tNatsTimeout,
	}

	fillMockData(t, cfg)

	n, err := InitializeTenantClient(cfg, tUsername, tPassword)
	require.NoError(t, err)

	err = n.EnsureObjectStore(&nats.ObjectStoreConfig{
		Bucket:      "test",
		Storage:     nats.FileStorage,
		Compression: true,
	})
	require.NoError(t, err)
}
