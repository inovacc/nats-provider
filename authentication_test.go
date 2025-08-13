package natsprovider

import (
	"testing"

	"github.com/google/uuid"
	"github.com/inovacc/nats-provider/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthenticationLoad(t *testing.T) {
	natsContainer := testutils.StartNATSServer(t)

	cfg := Config{
		URL:      natsContainer.URL,
		Name:     tNatsName,
		NKeySeed: bootstrapSeed,
		Timeout:  tNatsTimeout,
	}

	fillMockData(t, cfg)

	conn, err := InitializeTenantClient(cfg, tUsername, tPassword)
	require.NoError(t, err)

	auth, err := newAuthentication(tUsername, tPassword)
	require.NoError(t, err)

	if !auth.Exists(conn) {
		t.Fatal("user not found")
	}

	data, _, err := auth.Load()
	require.NoError(t, err)

	assert.Equal(t, tNatsName, data.Nats.Name)
}

func TestAuthenticationSave(t *testing.T) {
	natsContainer := testutils.StartNATSServer(t)

	cfg := Config{
		URL:      natsContainer.URL,
		Name:     tNatsName,
		NKeySeed: string(bootstrapSeed),
		Timeout:  tNatsTimeout,
	}

	fillMockData(t, cfg)

	conn, err := InitializeTenantClient(cfg, tUsername, tPassword)
	require.NoError(t, err)

	auth, err := newAuthentication(uuid.NewString(), uuid.NewString())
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

	data, _, err := auth.Load()
	require.NoError(t, err)

	assert.Equal(t, tNatsName, data.Nats.Name)
}
