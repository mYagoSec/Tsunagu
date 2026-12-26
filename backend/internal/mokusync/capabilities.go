package mokusync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// CapabilityRepositorySourceIdentityV2 is required before either side can exchange
	// source or chapter keys that include repository provenance.
	CapabilityRepositorySourceIdentityV2 = "repository-source-identity-v2"
	syncIdentityV2Prefix                 = "moku-sync:v2:"
	syncProtocolVersion                  = 1
)

var ErrPeerUpgradeRequired = errors.New("paired device must be updated to support repository-aware source sync")

// PeerHello is public, non-sensitive protocol metadata. Older peers return only node.
type PeerHello struct {
	Node            string   `json:"node"`
	Name            string   `json:"name,omitempty"`
	ProtocolVersion int      `json:"protocolVersion,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
}

type capabilityPeer interface {
	Hello(context.Context) (PeerHello, error)
}

func (e *Engine) Hello() PeerHello {
	return PeerHello{
		Node:            e.node,
		Name:            e.Name(),
		ProtocolVersion: syncProtocolVersion,
		Capabilities:    supportedSyncCapabilities(),
	}
}

// Keep this empty until the repository-aware key codec and projections are implemented.
// Advertising a feature before every read/write path understands it would risk data loss.
func supportedSyncCapabilities() []string {
	return []string{}
}

func hasSyncCapability(capabilities []string, want string) bool {
	for _, capability := range capabilities {
		if capability == want {
			return true
		}
	}
	return false
}

func operationUsesRepositorySourceV2(op Op) bool {
	if strings.HasPrefix(op.Key, syncIdentityV2Prefix) || strings.HasPrefix(op.Field, syncIdentityV2Prefix) {
		return true
	}
	// Source order stores a JSON array of source keys in its value.
	if op.Kind == KindTitleOrder && len(op.Value) > 0 {
		var keys []string
		if json.Unmarshal(op.Value, &keys) == nil {
			for _, key := range keys {
				if strings.HasPrefix(key, syncIdentityV2Prefix) {
					return true
				}
			}
		}
	}
	return false
}

func operationsUseRepositorySourceV2(operations []Op) bool {
	for _, operation := range operations {
		if operationUsesRepositorySourceV2(operation) {
			return true
		}
	}
	return false
}

func requireLocalSyncCapabilities(operations ...[]Op) error {
	if err := requireSyncCapabilities(supportedSyncCapabilities(), operations...); err != nil {
		return fmt.Errorf("local implementation: %w", err)
	}
	return nil
}

func requireSyncCapabilities(capabilities []string, operations ...[]Op) error {
	for _, batch := range operations {
		if operationsUseRepositorySourceV2(batch) &&
			!hasSyncCapability(capabilities, CapabilityRepositorySourceIdentityV2) {
			return fmt.Errorf("%w: missing capability %q", ErrPeerUpgradeRequired, CapabilityRepositorySourceIdentityV2)
		}
	}
	return nil
}

func requirePeerCapabilities(ctx context.Context, peer Peer, operations []Op) error {
	if !operationsUseRepositorySourceV2(operations) {
		return nil
	}
	capable, ok := peer.(capabilityPeer)
	if !ok {
		return fmt.Errorf("%w: peer does not expose capability discovery", ErrPeerUpgradeRequired)
	}
	hello, err := capable.Hello(ctx)
	if err != nil {
		return fmt.Errorf("check paired device capabilities: %w", err)
	}
	return requireSyncCapabilities(hello.Capabilities, operations)
}
