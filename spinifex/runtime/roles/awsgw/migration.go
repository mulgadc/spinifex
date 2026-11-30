package awsgw

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
	"github.com/nats-io/nats.go/jetstream"
)

// migrationHTTPTimeout bounds one outbound call to AWS.
const migrationHTTPTimeout = 15 * time.Second

// migrationRegistration serves the connection actions. A gateway that cannot
// open the migration CA still starts; the actions then answer unavailable.
func migrationRegistration(ctx context.Context, js jetstream.JetStream, masterKey []byte) migrationawsapi.Deps {
	svc, err := migrationConnections(ctx, js, masterKey)
	if err != nil {
		slog.WarnContext(ctx, "AWS migration connections unavailable", "err", err)
		return migrationawsapi.Deps{}
	}
	return migrationawsapi.Deps{Connections: svc}
}

func migrationConnections(ctx context.Context, js jetstream.JetStream, masterKey []byte) (*connect.Service, error) {
	kv, err := connect.OpenBucket(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("open migration bucket: %w", err)
	}
	ca, err := connect.LoadOrCreateCA(ctx, kv, masterKey, time.Now())
	if err != nil {
		return nil, err
	}
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	if err != nil {
		return nil, err
	}
	httpc := &http.Client{Timeout: migrationHTTPTimeout}
	return &connect.Service{
		Store:    &connect.KVStore{KV: kv},
		CA:       ca,
		Issuer:   iss,
		Sessions: &issuer.Client{HTTP: httpc},
		Identity: &connect.STSReader{HTTP: httpc},
	}, nil
}
