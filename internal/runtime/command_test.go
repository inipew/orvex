package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestParseCommandPrefixesQuotesAndFlags(t *testing.T) {
	prefixes := []string{".", "..", "!"}
	specs := []FlagSpec{
		{Name: "verbose", Short: "v", Kind: FlagBool},
		{Name: "limit", Short: "n", Kind: FlagString},
		{Name: "tag", Short: "t", Kind: FlagString, Repeatable: true},
	}

	// Longest-prefix match (".." before ".") and case normalization.
	res, err := ParseCommand(`..PiNg --verbose -n=5 -t a --tag "two \"words\"" 'single quote' -- --not-a-flag`, prefixes, specs)
	if err != nil {
		t.Fatalf("ParseCommand: %v", err)
	}
	if res.Prefix != ".." || res.Command != "ping" {
		t.Fatalf("Prefix/Command = (%q, %q), want (\"..\", \"ping\")", res.Prefix, res.Command)
	}
	if !res.Flags["verbose"].Bool || !res.Flags["verbose"].Set {
		t.Fatalf("verbose flag = %+v, want true/Set", res.Flags["verbose"])
	}
	if res.Flags["limit"].String != "5" {
		t.Fatalf("limit = %q, want 5", res.Flags["limit"].String)
	}
	if len(res.Flags["tag"].Values) != 2 || res.Flags["tag"].Values[1] != `two "words"` {
		t.Fatalf("tag values = %v, want [a, two \"words\"]", res.Flags["tag"].Values)
	}
	if len(res.Args) != 2 || res.Args[0] != "single quote" || res.Args[1] != "--not-a-flag" {
		t.Fatalf("Args = %v, want [single quote --not-a-flag]", res.Args)
	}

	// Non-command text.
	if _, err := ParseCommand("hello world", prefixes, specs); !errors.Is(err, ErrNotACommand) {
		t.Fatalf("non-command err = %v, want ErrNotACommand", err)
	}

	// Unterminated quote.
	if _, err := ParseCommand(`.ping "unclosed`, prefixes, specs); !errors.Is(err, ErrUnterminatedQuote) {
		t.Fatalf("unterminated quote err = %v, want ErrUnterminatedQuote", err)
	}

	// Unknown flag.
	if _, err := ParseCommand(`.ping --bogus`, prefixes, specs); !errors.Is(err, ErrUnknownFlag) {
		t.Fatalf("unknown flag err = %v, want ErrUnknownFlag", err)
	}

	// Duplicate non-repeatable flag.
	if _, err := ParseCommand(`.ping -v --verbose`, prefixes, specs); !errors.Is(err, ErrDuplicateFlag) {
		t.Fatalf("duplicate flag err = %v, want ErrDuplicateFlag", err)
	}
}

type fakeTGResponderAPI struct {
	sendCalls    int
	editCalls    int
	reactCalls   int
	deleteCalls  atomic.Int32
	chanDelCalls atomic.Int32
	editErr      error
	deleteErr    error
	lastEmoji    string
	deletedCh    chan int
}

func (f *fakeTGResponderAPI) MessagesSendMessage(_ context.Context, _ *tg.MessagesSendMessageRequest) (tg.UpdatesClass, error) {
	f.sendCalls++
	return &tg.UpdateShortSentMessage{ID: 700 + f.sendCalls}, nil
}

func (f *fakeTGResponderAPI) MessagesEditMessage(_ context.Context, _ *tg.MessagesEditMessageRequest) (tg.UpdatesClass, error) {
	f.editCalls++
	if f.editErr != nil {
		return nil, f.editErr
	}
	return &tg.Updates{}, nil
}

func (f *fakeTGResponderAPI) MessagesSendReaction(_ context.Context, req *tg.MessagesSendReactionRequest) (tg.UpdatesClass, error) {
	f.reactCalls++
	if len(req.Reaction) > 0 {
		if em, ok := req.Reaction[0].(*tg.ReactionEmoji); ok {
			f.lastEmoji = em.Emoticon
		}
	}
	return &tg.Updates{}, nil
}

func (f *fakeTGResponderAPI) MessagesDeleteMessages(_ context.Context, req *tg.MessagesDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error) {
	f.deleteCalls.Add(1)
	if f.deletedCh != nil && len(req.ID) > 0 {
		f.deletedCh <- req.ID[0]
	}
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	return &tg.MessagesAffectedMessages{}, nil
}

func (f *fakeTGResponderAPI) ChannelsDeleteMessages(_ context.Context, req *tg.ChannelsDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error) {
	f.chanDelCalls.Add(1)
	if f.deletedCh != nil && len(req.ID) > 0 {
		f.deletedCh <- req.ID[0]
	}
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	return &tg.MessagesAffectedMessages{}, nil
}

func TestResponderEditOrReplyReactAndAutoDeleteContract(t *testing.T) {
	ctx := context.Background()
	peer := &tg.InputPeerUser{UserID: 10, AccessHash: 20}

	// Outgoing message -> edits trigger message.
	api := &fakeTGResponderAPI{}
	rOut, err := NewTGResponder(TGResponderConfig{
		API:          api,
		InputPeer:    peer,
		TriggerMsgID: 55,
		IsOutgoing:   true,
	})
	if err != nil {
		t.Fatalf("NewTGResponder: %v", err)
	}
	id, err := rOut.EditOrReply(ctx, "updated")
	if err != nil || id != 55 || api.editCalls != 1 || api.sendCalls != 0 {
		t.Fatalf("outgoing EditOrReply = (%d, %v) edit=%d send=%d", id, err, api.editCalls, api.sendCalls)
	}

	// Outgoing edit fails with MESSAGE_ID_INVALID -> falls back to Reply.
	apiFallback := &fakeTGResponderAPI{
		editErr: &tgerr.Error{Code: 400, Message: "MESSAGE_ID_INVALID", Type: "MESSAGE_ID_INVALID"},
	}
	rFallback, _ := NewTGResponder(TGResponderConfig{
		API:          apiFallback,
		InputPeer:    peer,
		TriggerMsgID: 55,
		IsOutgoing:   true,
	})
	id, err = rFallback.EditOrReply(ctx, "fallback")
	if err != nil || id != 701 || apiFallback.editCalls != 1 || apiFallback.sendCalls != 1 {
		t.Fatalf("fallback EditOrReply = (%d, %v) edit=%d send=%d", id, err, apiFallback.editCalls, apiFallback.sendCalls)
	}

	// Incoming message -> replies directly without attempting edit.
	apiIn := &fakeTGResponderAPI{}
	rIn, _ := NewTGResponder(TGResponderConfig{
		API:          apiIn,
		InputPeer:    peer,
		TriggerMsgID: 66,
		IsOutgoing:   false,
	})
	id, err = rIn.EditOrReply(ctx, "reply")
	if err != nil || id != 701 || apiIn.editCalls != 0 || apiIn.sendCalls != 1 {
		t.Fatalf("incoming EditOrReply = (%d, %v) edit=%d send=%d", id, err, apiIn.editCalls, apiIn.sendCalls)
	}

	// React and P2-D AutoDelete contract sentinel.
	if err := rIn.React(ctx, 66, "👍"); err != nil || apiIn.reactCalls != 1 || apiIn.lastEmoji != "👍" {
		t.Fatalf("React = %v, calls=%d emoji=%q", err, apiIn.reactCalls, apiIn.lastEmoji)
	}
	if err := rIn.AutoDelete(ctx, 66, time.Second); !errors.Is(err, ErrAutoDeleteUnavailable) {
		t.Fatalf("P2-D AutoDelete = %v, want ErrAutoDeleteUnavailable", err)
	}
}

func TestAdminCacheTTLEvictionSingleflightAndInvalidation(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	// 1. TTL expiration, bounded capacity eviction, and transient error non-caching.
	var rpcCalls atomic.Int32
	var returnErr atomic.Bool
	cache, err := NewAdminCache(AdminCacheConfig{
		TTL:        10 * time.Second,
		MaxEntries: 2,
		RPCTimeout: time.Second,
		Now:        clock,
		Check: func(_ context.Context, _ PeerKey, userID int64) (bool, error) {
			rpcCalls.Add(1)
			if returnErr.Load() {
				return false, errors.New("transient rpc failure")
			}
			return userID%2 == 0, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache: %v", err)
	}

	peer := PeerKey{Kind: PeerChannel, ID: 100}
	returnErr.Store(true)
	if _, err := cache.IsAdmin(ctx, peer, 2); err == nil {
		t.Fatal("expected error on transient RPC failure")
	}
	if cache.Len() != 0 {
		t.Fatalf("transient RPC error must not be cached, len=%d", cache.Len())
	}

	returnErr.Store(false)
	ok, err := cache.IsAdmin(ctx, peer, 2)
	if err != nil || !ok {
		t.Fatalf("IsAdmin(2) = (%v, %v), want (true, nil)", ok, err)
	}
	// Cache hit within 10s TTL.
	advance(5 * time.Second)
	ok, err = cache.IsAdmin(ctx, peer, 2)
	if err != nil || !ok || rpcCalls.Load() != 2 {
		t.Fatalf("expected cache hit, ok=%v err=%v calls=%d", ok, err, rpcCalls.Load())
	}

	// Bounded capacity = 2: add user 3 and user 4 -> user 2 evicted.
	_, _ = cache.IsAdmin(ctx, peer, 3)
	_, _ = cache.IsAdmin(ctx, peer, 4)
	if cache.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", cache.Len())
	}

	// TTL expiration after 10s.
	advance(11 * time.Second)
	before := rpcCalls.Load()
	_, _ = cache.IsAdmin(ctx, peer, 4)
	if rpcCalls.Load() != before+1 {
		t.Fatal("expected expired entry to trigger fresh RPC")
	}

	// 2. Singleflight detached context: caller 1 cancelling must NOT abort caller 2,
	// and Invalidate during in-flight RPC prevents stale write-back.
	rpcEntered := make(chan struct{})
	rpcRelease := make(chan struct{})
	var sfCalls atomic.Int32
	sfCache, err := NewAdminCache(AdminCacheConfig{
		TTL:        10 * time.Second,
		MaxEntries: 4,
		RPCTimeout: 2 * time.Second,
		RootCtx:    ctx,
		Check: func(rpcCtx context.Context, _ PeerKey, _ int64) (bool, error) {
			sfCalls.Add(1)
			close(rpcEntered)
			<-rpcRelease
			if rpcCtx.Err() != nil {
				return false, rpcCtx.Err()
			}
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache sf: %v", err)
	}

	c1Ctx, c1Cancel := context.WithCancel(ctx)
	c1Err := make(chan error, 1)
	c2Res := make(chan bool, 1)
	c2Err := make(chan error, 1)

	go func() {
		_, e := sfCache.IsAdmin(c1Ctx, peer, 99)
		c1Err <- e
	}()
	<-rpcEntered
	go func() {
		v, e := sfCache.IsAdmin(ctx, peer, 99)
		c2Res <- v
		c2Err <- e
	}()

	// Wait until caller 2 has joined the in-flight singleflight call.
	deadline := time.Now().Add(2 * time.Second)
	for sfCache.InflightWaiters(peer, 99) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for caller 2 to join singleflight")
		}
	}

	// Cancel caller 1; caller 1 returns context.Canceled immediately.
	c1Cancel()
	if err := <-c1Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	// Invalidate while RPC is in flight -> stale write-back must be suppressed.
	sfCache.Invalidate(peer, 99)
	close(rpcRelease)

	if err := <-c2Err; err != nil {
		t.Fatalf("caller 2 err = %v, want nil (detached RPC ctx)", err)
	}
	if !<-c2Res {
		t.Fatal("expected caller 2 to receive true")
	}
	if sfCalls.Load() != 1 {
		t.Fatalf("sfCalls = %d, want 1 (singleflight deduplication)", sfCalls.Load())
	}
	if sfCache.Len() != 0 {
		t.Fatalf("invalidated in-flight RPC must not repopulate cache, len=%d", sfCache.Len())
	}
}

type fakePolicyStore struct {
	disabledChats map[PeerKey]bool
	sudoUsers     map[int64]bool
	sudoCmds      map[string]bool
}

func (f *fakePolicyStore) IsChatDisabled(_ context.Context, peer PeerKey) (bool, error) {
	return f.disabledChats[peer], nil
}
func (f *fakePolicyStore) IsSudoUser(_ context.Context, userID int64) (bool, error) {
	return f.sudoUsers[userID], nil
}
func (f *fakePolicyStore) IsSudoCommandAllowed(_ context.Context, cmd string) (bool, error) {
	return f.sudoCmds[cmd], nil
}

func TestMiddlewareAuthorizationPipeline(t *testing.T) {
	ctx := context.Background()
	store := &fakePolicyStore{
		disabledChats: map[PeerKey]bool{{Kind: PeerChat, ID: 999}: true},
		sudoUsers:     map[int64]bool{200: true},
		sudoCmds:      map[string]bool{"ping": true},
	}

	adminCache, _ := NewAdminCache(AdminCacheConfig{
		MaxEntries: 8,
		Check: func(_ context.Context, _ PeerKey, userID int64) (bool, error) {
			return userID == 200, nil
		},
	})

	var ran atomic.Int32
	baseHandler := func(_ *CommandContext) error {
		ran.Add(1)
		return nil
	}

	// 1. #noub chat opt-out drops non-owner, allows owner.
	chain := BuildCommandChain(CommandPolicy{Name: "ping", AllowedScopes: ScopeGroup}, store, adminCache, nil, baseHandler)
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 10}, ChatTitle: "Fun #NoUB Chat", Command: "ping"}); err != nil {
		t.Fatalf("#noub drop returned error: %v", err)
	}
	if ran.Load() != 0 {
		t.Fatal("#noub must drop non-owner commands")
	}
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 1, Peer: PeerKey{Kind: PeerChat, ID: 10}, ChatTitle: "Fun #NoUB Chat", Command: "ping"}); err != nil {
		t.Fatalf("owner in #noub failed: %v", err)
	}
	if ran.Load() != 1 {
		t.Fatal("owner must still run in #noub chat")
	}

	// 2. Scope gating rejects private chat when only ScopeGroup is allowed.
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerUser, ID: 200}, Command: "ping"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("scope mismatch err = %v, want ErrScopeDenied", err)
	}

	// 3. Sudo allowed for "ping" (in addscmd), denied for "eval" (not in addscmd) and OwnerOnly.
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 10}, Command: "ping"}); err != nil {
		t.Fatalf("sudo allowed cmd failed: %v", err)
	}
	ownerOnlyChain := BuildCommandChain(CommandPolicy{Name: "ping", AllowedScopes: ScopeGroup, OwnerOnly: true}, store, adminCache, nil, baseHandler)
	if err := ownerOnlyChain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 10}, Command: "ping"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("sudo on OwnerOnly err = %v, want ErrUnauthorized", err)
	}
	unlistedChain := BuildCommandChain(CommandPolicy{Name: "restart", AllowedScopes: ScopeGroup}, store, adminCache, nil, baseHandler)
	if err := unlistedChain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 10}, Command: "restart"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("sudo on unlisted cmd err = %v, want ErrUnauthorized", err)
	}

	// 4. OnlyAdmins checks AdminCache.
	adminChain := BuildCommandChain(CommandPolicy{Name: "ping", AllowedScopes: ScopeGroup, OnlyAdmins: true}, store, adminCache, nil, baseHandler)
	if err := adminChain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 10}, Command: "ping"}); err != nil {
		t.Fatalf("admin user failed OnlyAdmins: %v", err)
	}

	// 5. RecoveryMW isolates panics.
	panicChain := BuildCommandChain(CommandPolicy{Name: "ping", AllowedScopes: ScopeGroup}, store, adminCache, nil, func(_ *CommandContext) error {
		panic("boom")
	})
	if err := panicChain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 1, Peer: PeerKey{Kind: PeerChat, ID: 10}, Command: "ping"}); !errors.Is(err, ErrHandlerPanic) {
		t.Fatalf("panic recovery err = %v, want ErrHandlerPanic", err)
	}
}

func TestAdminCacheInvalidationGenerationIsolation(t *testing.T) {
	ctx := context.Background()
	peer := PeerKey{Kind: PeerChannel, ID: 777}

	rpc1Entered := make(chan struct{})
	rpc1Release := make(chan struct{})
	rpc2Entered := make(chan struct{})
	rpc2Release := make(chan struct{})
	var callNum atomic.Int32

	cache, err := NewAdminCache(AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  4,
		MaxInflight: 8,
		RPCTimeout:  2 * time.Second,
		RootCtx:     ctx,
		Check: func(_ context.Context, _ PeerKey, userID int64) (bool, error) {
			n := callNum.Add(1)
			if userID == 10 && n == 1 {
				close(rpc1Entered)
				<-rpc1Release
				return true, nil // Stale generation 1 result: true
			}
			if userID == 10 && n == 2 {
				close(rpc2Entered)
				<-rpc2Release
				return false, nil // Fresh generation 2 result: false
			}
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache: %v", err)
	}

	// 1. Start generation-1 lookup and hold it in flight.
	res1Ch := make(chan bool, 1)
	err1Ch := make(chan error, 1)
	go func() {
		v, e := cache.IsAdmin(ctx, peer, 10)
		res1Ch <- v
		err1Ch <- e
	}()
	<-rpc1Entered

	// 2. Invalidate while RPC 1 is in flight -> detaches stale flight.
	cache.Invalidate(peer, 10)

	// 3. Start generation-2 lookup BEFORE RPC 1 finishes -> must start RPC 2, NOT join RPC 1!
	res2Ch := make(chan bool, 1)
	err2Ch := make(chan error, 1)
	go func() {
		v, e := cache.IsAdmin(ctx, peer, 10)
		res2Ch <- v
		err2Ch <- e
	}()
	select {
	case <-rpc2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("new lookup after Invalidate must start a new RPC instead of joining stale flight")
	}

	// 4. Complete RPC 1 (stale=true) FIRST, verify it does not overwrite cache or affect caller 2.
	close(rpc1Release)
	if err := <-err1Ch; err != nil {
		t.Fatalf("caller 1 err = %v, want nil", err)
	}
	if !<-res1Ch {
		t.Fatal("caller 1 (pre-invalidate) should receive generation-1 result true")
	}
	if cache.Len() != 0 {
		t.Fatalf("stale RPC 1 must not populate cache, len=%d", cache.Len())
	}

	// 5. Complete RPC 2 (fresh=false); caller 2 receives false and cache stores false.
	close(rpc2Release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("caller 2 err = %v, want nil", err)
	}
	if <-res2Ch {
		t.Fatal("caller 2 (post-invalidate) must receive generation-2 result false, not stale true")
	}
	// Subsequent hit returns cached false without a 3rd RPC.
	got, err := cache.IsAdmin(ctx, peer, 10)
	if err != nil || got || callNum.Load() != 2 {
		t.Fatalf("cached lookup = (%v, %v) calls=%d, want (false, nil) calls=2", got, err, callNum.Load())
	}

	// 6. Verify InvalidatePeer detaches in-flight lookups for all users of that peer.
	p1Entered := make(chan struct{})
	p1Release := make(chan struct{})
	p2Entered := make(chan struct{})
	p2Release := make(chan struct{})
	var peerCalls atomic.Int32
	peerCache, _ := NewAdminCache(AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  4,
		MaxInflight: 8,
		Check: func(_ context.Context, _ PeerKey, userID int64) (bool, error) {
			if peerCalls.Add(1) == 1 {
				close(p1Entered)
				<-p1Release
				return true, nil
			}
			close(p2Entered)
			<-p2Release
			return false, nil
		},
	})

	g1 := make(chan bool, 1)
	go func() {
		v, _ := peerCache.IsAdmin(ctx, peer, 20)
		g1 <- v
	}()
	<-p1Entered
	peerCache.InvalidatePeer(peer)

	g2 := make(chan bool, 1)
	go func() {
		v, _ := peerCache.IsAdmin(ctx, peer, 20)
		g2 <- v
	}()
	select {
	case <-p2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("lookup after InvalidatePeer must not join stale flight")
	}
	close(p1Release)
	close(p2Release)
	if !<-g1 || <-g2 {
		t.Fatal("expected g1=true and g2=false across InvalidatePeer")
	}
}

func TestAdminCacheBoundedInflightAndEviction(t *testing.T) {
	ctx := context.Background()

	// 1. MaxInflight = 2: 2 unique flights allowed, 3rd unique key fails fast,
	// while joining an existing flight does NOT consume an extra slot.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32

	cache, err := NewAdminCache(AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  3,
		MaxInflight: 2,
		RPCTimeout:  2 * time.Second,
		Check: func(_ context.Context, _ PeerKey, _ int64) (bool, error) {
			calls.Add(1)
			entered <- struct{}{}
			<-release
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache: %v", err)
	}

	peer := PeerKey{Kind: PeerChat, ID: 55}
	var wg sync.WaitGroup
	for _, uid := range []int64{1, 2} {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			_, _ = cache.IsAdmin(ctx, peer, id)
		}(uid)
	}
	<-entered
	<-entered

	if got := cache.ActiveInflight(); got != 2 {
		t.Fatalf("ActiveInflight = %d, want 2", got)
	}

	// Joining existing key 1 must NOT fail with ErrAdminCacheInflightFull.
	wg.Add(1)
	joinErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, e := cache.IsAdmin(ctx, peer, 1)
		joinErr <- e
	}()

	// Unique key 3 when MaxInflight=2 is full must fail fast with ErrAdminCacheInflightFull.
	if _, err := cache.IsAdmin(ctx, peer, 3); !errors.Is(err, ErrAdminCacheInflightFull) {
		t.Fatalf("3rd unique key err = %v, want ErrAdminCacheInflightFull", err)
	}

	close(release)
	wg.Wait()
	if err := <-joinErr; err != nil {
		t.Fatalf("joining existing flight failed: %v", err)
	}

	// 2. Repeated invalidate/reinsert on same and multiple keys must keep
	// EvictionQueueLen() == Len() <= MaxEntries (zero stale key accumulation).
	stressCache, err := NewAdminCache(AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  3,
		MaxInflight: 4,
		Check: func(_ context.Context, _ PeerKey, _ int64) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache stress: %v", err)
	}
	for i := 0; i < 200; i++ {
		uid := int64(i % 5)
		if _, err := stressCache.IsAdmin(ctx, peer, uid); err != nil {
			t.Fatalf("stress IsAdmin(%d): %v", uid, err)
		}
		if i%2 == 0 {
			stressCache.Invalidate(peer, uid)
		}
		if stressCache.Len() > 3 || stressCache.EvictionQueueLen() != stressCache.Len() {
			t.Fatalf("eviction invariant violated at iter %d: Len=%d EvictionQueueLen=%d",
				i, stressCache.Len(), stressCache.EvictionQueueLen())
		}
	}
}

func TestValidateFlagSpecsAndAdminCacheWaiterDecrement(t *testing.T) {
	// 1. FlagSpec validation rejects duplicate names, duplicate shorts, and unknown FlagKind.
	if err := ValidateFlagSpecs([]FlagSpec{{Name: "a", Kind: FlagBool}, {Name: "a", Kind: FlagString}}); !errors.Is(err, ErrInvalidFlagSpec) {
		t.Fatalf("duplicate FlagSpec.Name = %v, want ErrInvalidFlagSpec", err)
	}
	if err := ValidateFlagSpecs([]FlagSpec{{Name: "a", Short: "x", Kind: FlagBool}, {Name: "b", Short: "x", Kind: FlagString}}); !errors.Is(err, ErrInvalidFlagSpec) {
		t.Fatalf("duplicate FlagSpec.Short = %v, want ErrInvalidFlagSpec", err)
	}
	if err := ValidateFlagSpecs([]FlagSpec{{Name: "a", Kind: FlagKind(99)}}); !errors.Is(err, ErrInvalidFlagSpec) {
		t.Fatalf("unknown FlagKind = %v, want ErrInvalidFlagSpec", err)
	}

	// 2. AdminCache.InflightWaiters decrements back to 0 on caller cancellation and completion.
	ctx := context.Background()
	peer := PeerKey{Kind: PeerChat, ID: 42}
	entered := make(chan struct{})
	release := make(chan struct{})

	cache, err := NewAdminCache(AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  4,
		MaxInflight: 4,
		Check: func(_ context.Context, _ PeerKey, _ int64) (bool, error) {
			close(entered)
			<-release
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache: %v", err)
	}

	c1Ctx, c1Cancel := context.WithCancel(ctx)
	c1Err := make(chan error, 1)
	go func() { _, e := cache.IsAdmin(c1Ctx, peer, 7); c1Err <- e }()
	<-entered

	if got := cache.InflightWaiters(peer, 7); got != 1 {
		t.Fatalf("InflightWaiters before cancel = %d, want 1", got)
	}
	c1Cancel()
	<-c1Err

	if got := cache.InflightWaiters(peer, 7); got != 0 {
		t.Fatalf("InflightWaiters after caller cancel = %d, want 0", got)
	}
	close(release)
}

func TestChatOptOutMWLogsSkippedOutcome(t *testing.T) {
	ctx := context.Background()
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	store := &fakePolicyStore{
		disabledChats: map[PeerKey]bool{
			{Kind: PeerChat, ID: 99}: true,
		},
	}

	var ran atomic.Int32
	chain := BuildCommandChain(
		CommandPolicy{Name: "ping", AllowedScopes: ScopeGroup, Public: true},
		store,
		nil,
		logger,
		func(_ *CommandContext) error {
			ran.Add(1)
			return nil
		},
	)

	// 1. Disabled chat via PolicyStore -> skipped_opt_out (not "executed").
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 99}, Command: "ping"}); err != nil {
		t.Fatalf("disabled chat err = %v, want nil", err)
	}
	// 2. #noub chat title -> skipped_opt_out.
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 100}, ChatTitle: "Chat #noub", Command: "ping"}); err != nil {
		t.Fatalf("#noub chat err = %v, want nil", err)
	}
	// 3. Normal chat -> executed.
	if err := chain(&CommandContext{Ctx: ctx, SelfID: 1, SenderID: 200, Peer: PeerKey{Kind: PeerChat, ID: 101}, Command: "ping"}); err != nil {
		t.Fatalf("normal chat err = %v, want nil", err)
	}

	if ran.Load() != 1 {
		t.Fatalf("handler ran %d times, want 1", ran.Load())
	}
	entries := logs.All()
	if len(entries) != 3 {
		t.Fatalf("log entries = %d, want 3", len(entries))
	}
	for i, wantOutcome := range []string{"skipped_opt_out", "skipped_opt_out", "executed"} {
		got := entries[i].ContextMap()["outcome"]
		if got != wantOutcome {
			t.Fatalf("entry[%d] outcome = %v, want %q", i, got, wantOutcome)
		}
	}
}

func TestCommandContextPreservesDispatchedAt(t *testing.T) {
	ts := time.Now().Add(-10 * time.Millisecond)
	var seen time.Time
	chain := BuildCommandChain(
		CommandPolicy{Name: "ping", AllowedScopes: ScopeAll, Public: true},
		nil,
		nil,
		nil,
		func(c *CommandContext) error {
			seen = c.DispatchedAt
			return nil
		},
	)
	if err := chain(&CommandContext{
		Ctx:          context.Background(),
		SelfID:       1,
		SenderID:     1,
		Peer:         PeerKey{Kind: PeerUser, ID: 1},
		Command:      "ping",
		DispatchedAt: ts,
	}); err != nil {
		t.Fatalf("chain: %v", err)
	}
	if !seen.Equal(ts) {
		t.Fatalf("DispatchedAt = %v, want %v", seen, ts)
	}

	// NewCommandContext populates DispatchedAt automatically when zero.
	ctxAuto := NewCommandContext(CommandContextParams{
		Ctx:      context.Background(),
		SelfID:   1,
		SenderID: 1,
		Peer:     PeerKey{Kind: PeerUser, ID: 1},
		Parsed:   ParseResult{Command: "ping"},
	})
	if ctxAuto.DispatchedAt.IsZero() {
		t.Fatal("expected NewCommandContext to populate non-zero DispatchedAt")
	}

	// C6: NewCommandContext defensively copies Args, Flags.Values, and Entities.
	origArgs := []string{"a"}
	origVals := []string{"v1"}
	origFlags := map[string]FlagValue{"tag": {Values: origVals, Set: true}}
	cCopy := NewCommandContext(CommandContextParams{
		Ctx:      context.Background(),
		SelfID:   1,
		SenderID: 1,
		Peer:     PeerKey{Kind: PeerUser, ID: 1},
		Parsed:   ParseResult{Command: "ping", Args: origArgs, Flags: origFlags},
	})
	cCopy.Args[0] = "mutated"
	cCopy.Flags["tag"].Values[0] = "mutated"
	if origArgs[0] != "a" || origVals[0] != "v1" {
		t.Fatalf("NewCommandContext did not isolate caller slices/maps: args=%v vals=%v", origArgs, origVals)
	}
}
