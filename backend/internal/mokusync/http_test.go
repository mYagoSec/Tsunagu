package mokusync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, n *node) *httptest.Server {
	srv := httptest.NewServer(&Handler{E: n.e})
	t.Cleanup(srv.Close)
	return srv
}

func TestPairThenSyncOverHTTP(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	phone := newNode(t, "phone", []int{3, 1, 4, 0, 5, 2})
	srv := serve(t, hub)

	code, _, err := hub.e.PairingCode(hub.ctx)
	if err != nil {
		t.Fatal(err)
	}
	node, err := phone.e.Connect(phone.ctx, srv.Client(), srv.URL, strings.ToLower(code))
	if err != nil {
		t.Fatal(err)
	}
	if node != hub.e.Node() {
		t.Fatalf("paired with %s, want %s", node, hub.e.Node())
	}

	hub.setInLibrary(1, true)
	hub.setRead(1, 2, true)
	phone.setInLibrary(4, true)
	phone.setEpisodePosition(4, 0, 300, 1440)

	peers, nodes, err := phone.e.dialPeers(phone.ctx)
	if err != nil || len(peers) != 1 {
		t.Fatalf("dial peers: %v %v", peers, err)
	}
	peers[0].Client = srv.Client()
	if err := phone.e.SyncWith(phone.ctx, peers[0], nodes[0]); err != nil {
		t.Fatal(err)
	}
	if d := diff(hub.libraryState(), phone.libraryState()); d != "" {
		t.Fatalf("libraries differ:\n%s", d)
	}
	if d := diff(hub.crdtState(), phone.crdtState()); d != "" {
		t.Fatalf("sync state differs:\n%s", d)
	}
}

func TestPairingCodesWorkOnce(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	a := newNode(t, "a", nil)
	b := newNode(t, "b", nil)
	srv := serve(t, hub)
	code, _, err := hub.e.PairingCode(hub.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.Connect(a.ctx, srv.Client(), srv.URL, "WRONGCODE"); err == nil {
		t.Fatal("a wrong code paired")
	}
	if _, err := a.e.Connect(a.ctx, srv.Client(), srv.URL, code); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.Connect(b.ctx, srv.Client(), srv.URL, code); err == nil {
		t.Fatal("a used code paired a second device")
	}
}

func TestExchangeRejectsUnknownTokens(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	phone := newNode(t, "phone", nil)
	srv := serve(t, hub)
	code, _, _ := hub.e.PairingCode(hub.ctx)
	if _, err := phone.e.Connect(phone.ctx, srv.Client(), srv.URL, code); err != nil {
		t.Fatal(err)
	}
	stranger := newNode(t, "stranger", nil)
	for name, peer := range map[string]HTTPPeer{
		"no token":    {Address: srv.URL, Client: srv.Client()},
		"wrong token": {Address: srv.URL, Token: "deadbeef", Client: srv.Client()},
	} {
		err := stranger.e.SyncWith(stranger.ctx, peer, hub.e.Node())
		if err == nil || (!strings.Contains(err.Error(), "401") && !errors.Is(err, errUnauthorized)) {
			t.Errorf("%s: got %v, want 401", name, err)
		}
	}
	// The phone's token doesn't let another node speak as itself.
	peers, _, _ := phone.e.dialPeers(phone.ctx)
	peers[0].Client = srv.Client()
	if err := stranger.e.SyncWith(stranger.ctx, peers[0], hub.e.Node()); err == nil {
		t.Error("a token was accepted from a different node")
	}
}

func TestUnknownRoutesAreNotFound(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	srv := serve(t, hub)
	res, err := srv.Client().Get(srv.URL + PeerPrefix + "exchange")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET exchange = %d, want 404", res.StatusCode)
	}
}

func TestHelloAnnouncesOnlyImplementedCapabilities(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	srv := serve(t, hub)
	res, err := srv.Client().Get(srv.URL + PeerPrefix + "hello")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var got PeerHello
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Node != hub.e.Node() || got.Name != "desktop" || got.ProtocolVersion != syncProtocolVersion {
		t.Fatalf("hello = %+v, want the local node, name and protocol version", got)
	}
	if len(got.Capabilities) != 0 {
		t.Fatalf("hello advertised capabilities that are not implemented yet: %v", got.Capabilities)
	}
}

func TestLegacyHelloDecodesWithoutCapabilities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"node":"legacy-node"}`))
	}))
	defer srv.Close()

	hello, err := (HTTPPeer{Address: srv.URL, Client: srv.Client(), Node: "legacy-node"}).Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hello.Node != "legacy-node" || hello.ProtocolVersion != 0 || len(hello.Capabilities) != 0 {
		t.Fatalf("legacy hello = %+v, want node only and no capabilities", hello)
	}
}

func TestOperationRequiresRepositoryIdentityCapability(t *testing.T) {
	cases := []struct {
		name string
		op   Op
		want bool
	}{
		{name: "legacy source key", op: Op{Kind: KindTitleSource, Field: "eu.example.source\x1f123"}, want: false},
		{name: "v2 source field", op: Op{Kind: KindTitleSource, Field: syncIdentityV2Prefix + "source"}, want: true},
		{name: "v2 chapter key", op: Op{Kind: KindChapter, Key: syncIdentityV2Prefix + "chapter"}, want: true},
		{name: "v2 media key", op: Op{Kind: KindLibrary, Field: syncIdentityV2Prefix + "title"}, want: true},
		{name: "v2 source order", op: Op{Kind: KindTitleOrder, Value: json.RawMessage("[\"" + syncIdentityV2Prefix + "source\"]")}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := operationUsesRepositorySourceV2(tc.op); got != tc.want {
				t.Fatalf("operationUsesRepositorySourceV2() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestServeRejectsV2OperationsFromPeerWithoutCapability(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	_, err := hub.e.Serve(hub.ctx, ExchangeRequest{
		Node: "legacy-peer",
		Ops: []Op{{
			Origin: "legacy-peer", Seq: 1, Clock: "00000000000000000001",
			Kind: KindTitleSource, Field: syncIdentityV2Prefix + "source", Type: OpAdd,
		}},
	})
	if !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("Serve() error = %v, want ErrPeerUpgradeRequired", err)
	}
	for _, origin := range hub.strings("SELECT origin FROM sync_ops WHERE origin = 'legacy-peer'") {
		t.Fatalf("rejected v2 exchange persisted an operation from the legacy peer: %v", origin)
	}
}


type testCapabilityPeer struct {
	hello        PeerHello
	helloCalls   int
	exchangeCall int
	response     ExchangeResponse
	exchangeErr  error
}

func (p *testCapabilityPeer) Hello(context.Context) (PeerHello, error) {
	p.helloCalls++
	return p.hello, nil
}

func (p *testCapabilityPeer) Exchange(context.Context, ExchangeRequest) (ExchangeResponse, error) {
	p.exchangeCall++
	return p.response, p.exchangeErr
}

func seedRepositoryV2Operation(t *testing.T, n *node) {
	t.Helper()
	err := n.e.write(n.ctx, "test_seed_repository_v2", func(tx *sql.Tx) error {
		return n.e.emit(n.ctx, tx, Op{
			Kind: KindTitleSource, Key: "title-key",
			Field: syncIdentityV2Prefix + "source-key", Type: OpAdd,
		}, nowMillis())
	})
	if err != nil {
		t.Fatalf("seed v2 sync operation: %v", err)
	}
}

func TestSyncWithPreflightsBeforeSendingV2ToLegacyPeer(t *testing.T) {
	local := newNode(t, "desktop", nil)
	seedRepositoryV2Operation(t, local)
	peer := &testCapabilityPeer{hello: PeerHello{Node: "legacy-peer"}}

	err := local.e.SyncWith(local.ctx, peer, "legacy-peer")
	if !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("SyncWith() error = %v, want ErrPeerUpgradeRequired", err)
	}
	if peer.helloCalls != 1 {
		t.Fatalf("Hello() called %d times, want once", peer.helloCalls)
	}
	if peer.exchangeCall != 0 {
		t.Fatalf("Exchange() called %d times; v2 data must not be sent to a legacy peer", peer.exchangeCall)
	}
}

func TestSyncWithRejectsUnsupportedV2OperationsReturnedByPeer(t *testing.T) {
	local := newNode(t, "desktop", nil)
	peer := &testCapabilityPeer{
		hello: PeerHello{Node: "untrusted-peer"},
		response: ExchangeResponse{
			Node: "untrusted-peer",
			Ops: []Op{{
				Origin: "untrusted-peer",
				Seq:    1,
				Clock:  "00000000000000000001",
				Kind:   KindTitleSource,
				Field:  syncIdentityV2Prefix + "source",
				Type:   OpAdd,
			}},
		},
	}

	if err := local.e.SyncWith(local.ctx, peer, "untrusted-peer"); !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("SyncWith() error = %v, want ErrPeerUpgradeRequired for unsupported peer response", err)
	}
	if peer.exchangeCall != 1 {
		t.Fatalf("Exchange() called %d times, want once", peer.exchangeCall)
	}
	if got := local.strings("SELECT origin FROM sync_ops WHERE origin = 'untrusted-peer'"); len(got) != 0 {
		t.Fatalf("unsupported peer response changed the local sync log: %v", got)
	}
	if got := local.strings("SELECT node FROM sync_peers WHERE node = 'untrusted-peer'"); len(got) != 0 {
		t.Fatalf("unsupported peer response advanced saved peer state: %v", got)
	}
}

func TestServeDoesNotSendV2OperationsToLegacyPeer(t *testing.T) {
	local := newNode(t, "desktop", nil)
	seedRepositoryV2Operation(t, local)

	_, err := local.e.Serve(local.ctx, ExchangeRequest{
		Node: "legacy-peer",
		VV:   VersionVector{},
	})
	if !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("Serve() error = %v, want ErrPeerUpgradeRequired", err)
	}
}

func TestServeRejectsV2OperationsUntilLocalCapabilityIsImplemented(t *testing.T) {
	local := newNode(t, "desktop", nil)
	seedRepositoryV2Operation(t, local)

	_, err := local.e.Serve(local.ctx, ExchangeRequest{
		Node:         "capable-peer",
		VV:           VersionVector{},
		Capabilities: []string{CapabilityRepositorySourceIdentityV2},
	})
	if !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("Serve() error = %v, want local implementation guard", err)
	}
	if got := local.strings("SELECT node FROM sync_peers WHERE node = 'capable-peer'"); len(got) != 0 {
		t.Fatalf("unsupported local v2 exchange saved peer progress: %v", got)
	}
}


 

func TestPeerCapabilityPreflightRejectsLegacyPeer(t *testing.T) {
	peer := &testCapabilityPeer{hello: PeerHello{Node: "legacy-peer"}}
	op := Op{Kind: KindTitleSource, Field: syncIdentityV2Prefix + "source"}
	if err := requirePeerCapabilities(context.Background(), peer, []Op{op}); !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("requirePeerCapabilities() = %v, want ErrPeerUpgradeRequired", err)
	}
	if peer.helloCalls != 1 || peer.exchangeCall != 0 {
		t.Fatalf("legacy peer calls: hello=%d exchange=%d", peer.helloCalls, peer.exchangeCall)
	}
}

func TestLocalCapabilityGuardDoesNotTrustPeerSupportAlone(t *testing.T) {
	op := Op{Kind: KindTitleSource, Field: syncIdentityV2Prefix + "source"}
	if err := requireSyncCapabilities([]string{CapabilityRepositorySourceIdentityV2}, []Op{op}); err != nil {
		t.Fatalf("a capable peer should satisfy remote capability validation: %v", err)
	}
	if err := requireLocalSyncCapabilities([]Op{op}); !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("local capability guard = %v, want ErrPeerUpgradeRequired before v2 is implemented", err)
	}
}

func TestHTTPExchangeReturnsUpgradeRequiredWhenLegacyPeerCannotReceiveV2(t *testing.T) {
	hub := newNode(t, "desktop", nil)
	phone := newNode(t, "phone", nil)
	srv := serve(t, hub)
	code, _, err := hub.e.PairingCode(hub.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := phone.e.Connect(phone.ctx, srv.Client(), srv.URL, code); err != nil {
		t.Fatal(err)
	}
	seedRepositoryV2Operation(t, hub)

	peers, nodes, err := phone.e.dialPeers(phone.ctx)
	if err != nil || len(peers) != 1 {
		t.Fatalf("dial peers: %v %v", peers, err)
	}
	peer := peers[0]
	peer.Client = srv.Client()
	_, err = peer.Exchange(phone.ctx, ExchangeRequest{
		Node: phone.e.Node(),
		Name: "phone",
		VV:   VersionVector{},
	})
	if !errors.Is(err, ErrPeerUpgradeRequired) {
		t.Fatalf("HTTP Exchange() error = %v, want ErrPeerUpgradeRequired", err)
	}
	if len(nodes) != 1 || nodes[0] != hub.e.Node() {
		t.Fatalf("paired peer IDs = %v, want %s", nodes, hub.e.Node())
	}
}
