package graph

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"sync"

	"tsunagu/backend/internal/db/sqlcgen"
)

const keyInstanceID = "instance_id"

var instanceMu sync.Mutex

// aboutRequestsInstanceID avoids touching SQLite when a GraphQL client does not
// select instanceId. FieldRequested respects fragments and @skip/@include.
func aboutRequestsInstanceID(ctx context.Context) bool {
	if !graphql.HasOperationContext(ctx) || graphql.GetFieldContext(ctx) == nil {
		return false
	}
	return graphql.FieldRequested(ctx, "instanceId")
}

// instanceID returns this server's permanent id, creating it the first time a client asks.
func (r *Resolver) instanceID(ctx context.Context) (string, error) {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	id, err := r.Q.GetSetting(ctx, keyInstanceID)
	if err == nil && id != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id = hex.EncodeToString(b)
	if err := r.Q.SetSetting(ctx, sqlcgen.SetSettingParams{Key: keyInstanceID, Value: id}); err != nil {
		return "", err
	}
	return id, nil
}

// serverName is what clients label this server with; the product name when the owner hasn't set one.
func (r *Resolver) serverName() string {
	if r.Cfg != nil {
		if n := strings.TrimSpace(r.Cfg.Config().ServerName); n != "" {
			return n
		}
	}
	return r.Name
}
