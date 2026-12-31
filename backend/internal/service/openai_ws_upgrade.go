package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Some Responses providers answer large HTTP requests with 426 and accept them
// only over Responses WebSocket v2. This file changes the transport and nothing
// else: a WebSocket turn is presented to the caller as an ordinary SSE
// *http.Response, so failover, keepalive, first-output deadlines and usage
// accounting remain the single HTTP implementation.
//
// A connection remembers its last response. When the next request provably
// extends it, only the new input items are sent together with
// previous_response_id; in every other case the full request is sent. Agents
// that work in parallel share one conversation identity, so a conversation keeps
// one connection for each of its branches, within bounded idle-pool limits.
//
// gateway.openai_ws.force_http selects the default forwarding path and stays in
// charge of it; the upgrade applies only where a provider refuses HTTP or an
// account opted in.

// OpenAIWSUpgradeMinBytesExtraKey is an optional account extra. A positive value
// sends bodies of at least that size over WebSocket without waiting for a 426,
// a negative value disables the upgrade. Absent or zero: only learn from 426.
const OpenAIWSUpgradeMinBytesExtraKey = "openai_ws_upgrade_min_bytes"

const (
	openAIWSUpgradeLearnedTTL      = 10 * time.Minute
	openAIWSUpgradeHandshakeBreak  = time.Minute
	openAIWSUpgradeDialTimeout     = 5 * time.Second
	openAIWSUpgradeWriteTimeout    = 60 * time.Second
	openAIWSUpgradeIdleTTL         = 5 * time.Minute
	openAIWSUpgradeMaxAge          = 55 * time.Minute // providers close at 60 minutes
	openAIWSUpgradePingAfter       = 15 * time.Second
	openAIWSUpgradePingTimeout     = 2 * time.Second
	openAIWSUpgradeMaxPerAccount   = 32
	openAIWSUpgradeMaxPerKey       = 8
	openAIWSUpgradeErrorBodyLimit  = 64 << 10
	openAIWSUpgradeRejectedRetries = 2
)

type openAIWSUpgrader struct {
	mu       sync.Mutex
	learned  map[int64]openAIWSUpgradeLearned
	sessions map[string][]*openAIWSUpgradeSession
}

type openAIWSUpgradeLearned struct {
	minBytes     int
	until        time.Time
	blockedUntil time.Time
}

type openAIWSUpgradeFrame struct {
	arrived time.Time
	data    []byte
	err     error
}

// openAIWSUpgradeSession is owned by one turn while busy; its conversation
// state is only touched by that owner, and read under the lock while idle.
type openAIWSUpgradeSession struct {
	omitted   wsOmitted
	bridge    *wsTurnBridge
	key       string // empty: never reused
	accountID int64
	conn      openAIWSClientConn
	frames    chan openAIWSUpgradeFrame
	stop      context.CancelFunc
	createdAt time.Time

	busy      bool
	lastUsed  time.Time
	idle      *time.Timer
	lastPong  time.Time
	idlePongs int
	probe     chan struct{} // while an idle control Ping owns the socket, guarded by u.mu
	warm      bool

	prefix     *wsHistoryPrefix // immutable once published
	responseID string
	lastID     string // also remembered when explicit state prevents automatic increments
	options    openAIWSUpgradeMembers
	items      [][sha256.Size]byte // the last request's input, then its answer
	lastTurn   astraTurnSummary    // observation only, never used to choose a branch
	evidence   wsTurnEvidence      // observation only, never changes admission or billing
	answer     []openAIWSUpgradeMembers
}

// openAIWSUpgradeMembers holds the digest of every member of a JSON object.
type openAIWSUpgradeMembers map[string][sha256.Size]byte

// doOpenAIResponsesUpstream sends the request over HTTP and moves it to
// WebSocket when the provider requires that.
func (s *OpenAIGatewayService) doOpenAIResponsesUpstream(req *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	sendHTTP := func() (*http.Response, error) {
		return s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	}
	configured, eligible := openAIWSUpgradeConfig(req, account)
	if !eligible {
		return sendHTTP()
	}
	size := int(req.ContentLength)
	// Apply the short-turn policy per authenticated request. Never lower
	// the learned threshold for other traffic or bypass handshake backoff.
	if configured > 0 && astraPersistentWS(req) {
		configured = 1
	}
	direct := s.openaiWSUpgrade.wants(account.ID, configured, size)
	if direct {
		if resp, dispatched, err := s.openAIWSUpgradeRoundTrip(req, proxyURL, account); dispatched {
			return resp, err
		}
		// Nothing reached the provider, so HTTP is a first attempt, not a replay.
	}
	resp, err := sendHTTP()
	if err != nil || resp == nil || resp.StatusCode != http.StatusUpgradeRequired {
		return resp, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, openAIWSUpgradeErrorBodyLimit))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if direct || !openAIWSUpgradeDemanded(resp.Header, body) || !s.openaiWSUpgrade.learn(account.ID, size) {
		return resp, nil
	}
	// 426 rejects the protocol before any generation, so resending is free.
	if wsResp, dispatched, wsErr := s.openAIWSUpgradeRoundTrip(req, proxyURL, account); dispatched {
		return wsResp, wsErr
	}
	return resp, nil
}

func openAIWSUpgradeConfig(req *http.Request, account *Account) (minBytes int, eligible bool) {
	if req == nil || req.URL == nil || req.GetBody == nil || req.ContentLength <= 0 || account == nil ||
		account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey ||
		req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/responses") ||
		req.Header.Get("Content-Encoding") != "" || account.IsOpenAIWSForceHTTPEnabled() {
		return 0, false
	}
	minBytes = account.getExtraInt(OpenAIWSUpgradeMinBytesExtraKey)
	return minBytes, minBytes >= 0
}

func openAIWSUpgradeDemanded(header http.Header, body []byte) bool {
	return strings.EqualFold(strings.TrimSpace(header.Get("Upgrade")), "websocket") ||
		bytes.Contains(bytes.ToLower(body), []byte("websocket"))
}

func (u *openAIWSUpgrader) wants(accountID int64, configured, size int) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	state, now := u.learned[accountID], time.Now()
	if now.Before(state.blockedUntil) {
		return false
	}
	return (configured > 0 && size >= configured) || (now.Before(state.until) && size >= state.minBytes)
}

// learn records the size a provider rejected and reports whether an upgrade may
// be attempted now.
func (u *openAIWSUpgrader) learn(accountID int64, size int) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.learned == nil {
		u.learned = make(map[int64]openAIWSUpgradeLearned)
	}
	state, now := u.learned[accountID], time.Now()
	if !now.Before(state.until) || size < state.minBytes {
		state.minBytes = size
	}
	state.until = now.Add(openAIWSUpgradeLearnedTTL)
	u.learned[accountID] = state
	return !now.Before(state.blockedUntil)
}

func (u *openAIWSUpgrader) block(accountID int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.learned == nil {
		u.learned = make(map[int64]openAIWSUpgradeLearned)
	}
	state := u.learned[accountID]
	state.blockedUntil = time.Now().Add(openAIWSUpgradeHandshakeBreak)
	u.learned[accountID] = state
}

// openAIWSUpgradeRoundTrip performs one turn. dispatched is false only when the
// provider cannot have received a complete request.
func (s *OpenAIGatewayService) openAIWSUpgradeRoundTrip(req *http.Request, proxyURL string, account *Account) (_ *http.Response, dispatched bool, _ error) {
	parseStart := time.Now()
	turn, err := s.openaiWSUpgrade.parseUpgradeTurn(req, account.ID, proxyURL)
	if err != nil {
		return nil, false, err
	}
	ctx, u, started := req.Context(), &s.openaiWSUpgrade, time.Now()
	sess := u.checkout(ctx, turn)
	checked := time.Now()
	for rejected := 0; ; {
		reused, handshake := sess != nil, http.Header(nil)
		if sess == nil {
			if sess, handshake, err = s.dialOpenAIWSUpgrade(ctx, req, proxyURL, account.ID, turn.key); err != nil {
				if ctx.Err() == nil {
					u.block(account.ID)
					slog.Warn("openai_ws_upgrade_handshake_failed", "account_id", account.ID, "error", sanitizeUpstreamErrorMessage(err.Error()))
				}
				return nil, false, err
			}
		}
		frame, incremental, err := turn.frame(sess)
		if err != nil {
			u.release(sess, false)
			return nil, false, err
		}
		writeCtx, cancel := context.WithTimeout(ctx, openAIWSUpgradeWriteTimeout)
		err = sess.conn.WriteJSON(writeCtx, json.RawMessage(frame))
		cancel()
		if err != nil {
			// An incomplete WebSocket message cannot have been executed.
			u.release(sess, false)
			if reused && ctx.Err() == nil {
				sess = nil
				continue
			}
			return nil, false, err
		}
		sent := time.Now()
		first, eventType, arrived, err := sess.next(ctx, nil)
		if err != nil {
			u.release(sess, false)
			if openAIWSUpgradeRefused(err) {
				return openAIWSUpgradeErrorResponse(req, openAIWSUpgradeRefusal), true, nil
			}
			return nil, true, &HTTPUpstreamAttemptError{Err: err, RequestMayHaveBeenSent: true, ConnectionReused: reused, Elapsed: time.Since(started)}
		}
		if eventType == "error" {
			code, _, _ := parseOpenAIWSErrorEventFields(first)
			if rejected < openAIWSUpgradeRejectedRetries {
				// Both codes refuse the turn before generation starts.
				switch {
				case code == "previous_response_not_found" && incremental:
					rejected++
					sess.responseID = ""
					continue
				case code == "websocket_connection_limit_reached" && reused:
					rejected++
					u.release(sess, false)
					sess = nil
					continue
				}
			}
			u.release(sess, false)
			return openAIWSUpgradeErrorResponse(req, first), true, nil
		}
		if !incremental && turn.items != nil && len(turn.input) >= 8 {
			if hr := wsInspectHistory(turn.input); hr.pairs >= 4 {
				slog.Info("openai_ws_prior_pairs", "account_id", account.ID, "request_ref", turn.ref,
					"tool", hr.kind, "pairs", hr.pairs, "same_args_count", hr.sameArgs, "same_output_count", hr.sameResults)
			}
		}
		idleMS := int64(-1)
		if reused && !sess.lastUsed.IsZero() {
			idleMS = checked.Sub(sess.lastUsed).Milliseconds()
		}
		slog.Info("openai_ws_upgrade_turn", "astra_persistent_scope", astraPersistentWS(req), "idle_pongs", sess.idlePongs, "idle_reuse_ms", idleMS, "account_id", account.ID, "body_bytes", req.ContentLength,
			"sent_bytes", len(frame), "incremental", incremental, "connection_reused", reused, "changed", turn.changed(sess),
			"first_event_ms", time.Since(started).Milliseconds(), "request_ref", turn.ref,
			"prep_ms", started.Sub(parseStart).Milliseconds(), "checkout_ms", checked.Sub(started).Milliseconds(),
			"send_ms", sent.Sub(checked).Milliseconds(), "upstream_wait_ms", time.Since(sent).Milliseconds(), "memo_items", turn.memoItems, "state_continued", incremental && turn.omitted != sess.omitted, "echo_path", turn.echoPath(sess, incremental))
		// The session is exclusively owned until release. Only a completed
		// branch with a usable response ID can supply a prefix on a later turn.
		sess.prefix = turn.prefix
		body := &openAIWSUpgradeBody{incremental: incremental, direct: account.getExtraInt(OpenAIWSUpgradeMinBytesExtraKey) > 0, timing: wsTurnTiming{sent: sent}, ctx: ctx, upgrader: u, sess: sess, turn: turn, closed: make(chan struct{})}
		body.timing.observe(first, eventType, arrived)
		body.accept(first, eventType)
		header := openAIWSUpgradeResponseHeader(handshake)
		header.Set("Content-Type", "text/event-stream")
		// The handshake ID covers every turn of a connection; usage records need
		// one per turn.
		header.Del("X-Request-Id")
		if id := gjson.GetBytes(first, "response.id").String(); id != "" {
			header.Set("X-Request-Id", id)
		}
		return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: header, Body: body, ContentLength: -1, Request: req}, true, nil
	}
}

func (s *OpenAIGatewayService) dialOpenAIWSUpgrade(ctx context.Context, req *http.Request, proxyURL string, accountID int64, key string) (*openAIWSUpgradeSession, http.Header, error) {
	target := *req.URL
	switch target.Scheme {
	case "https":
		target.Scheme = "wss"
	case "http":
		target.Scheme = "ws"
	}
	headers := req.Header.Clone()
	for _, name := range []string{"Content-Type", "Content-Length", "Accept", "Accept-Encoding", "Connection"} {
		headers.Del(name)
	}
	headers.Set("OpenAI-Beta", openAIWSBetaV2Value)
	dialCtx, cancel := context.WithTimeout(ctx, openAIWSUpgradeDialTimeout)
	defer cancel()
	conn, _, handshake, err := s.getOpenAIWSPassthroughDialer().Dial(dialCtx, target.String(), headers, proxyURL)
	if err != nil {
		return nil, nil, err
	}
	readCtx, stop := context.WithCancel(context.Background())
	sess := &openAIWSUpgradeSession{accountID: accountID, conn: conn, stop: stop,
		frames: make(chan openAIWSUpgradeFrame, 64), createdAt: time.Now(), busy: true}
	// The resident reader answers provider pings between turns and notices a
	// connection that was closed while idle.
	go func() {
		for {
			data, err := conn.ReadMessage(readCtx)
			select {
			case sess.frames <- openAIWSUpgradeFrame{data: data, err: err, arrived: time.Now()}:
			case <-readCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	s.openaiWSUpgrade.store(sess, key)
	return sess, handshake, nil
}

func closeOpenAIWSUpgradeSession(sess *openAIWSUpgradeSession) {
	sess.stop()
	if force, ok := sess.conn.(openAIWSForceCloser); ok {
		_ = force.CloseNow()
		return
	}
	_ = sess.conn.Close()
}

// store makes a dialed session reusable while its conversation and the account
// have room, or an idle session can give way.
func (u *openAIWSUpgrader) store(sess *openAIWSUpgradeSession, key string) {
	if key == "" {
		return
	}
	var evicted *openAIWSUpgradeSession
	u.mu.Lock()
	defer func() {
		u.mu.Unlock()
		if evicted != nil {
			closeOpenAIWSUpgradeSession(evicted)
		}
	}()
	full := u.sessions[key]
	if len(full) < openAIWSUpgradeMaxPerKey {
		full = nil
		for _, sessions := range u.sessions {
			if sessions[0].accountID == sess.accountID {
				full = append(full, sessions...)
			}
		}
		if len(full) < openAIWSUpgradeMaxPerAccount {
			full = nil
		}
	}
	if full != nil {
		if evicted = longestIdleOpenAIWSUpgradeSession(full); evicted == nil {
			return
		}
		u.removeLocked(evicted)
	}
	if u.sessions == nil {
		u.sessions = make(map[string][]*openAIWSUpgradeSession)
	}
	sess.key = key
	u.sessions[key] = append(u.sessions[key], sess)
}

func longestIdleOpenAIWSUpgradeSession(sessions []*openAIWSUpgradeSession) (oldest *openAIWSUpgradeSession) {
	for _, sess := range sessions {
		if !sess.busy && sess.probe == nil && (oldest == nil || sess.lastUsed.Before(oldest.lastUsed)) {
			oldest = sess
		}
	}
	return oldest
}

func (u *openAIWSUpgrader) removeLocked(sess *openAIWSUpgradeSession) {
	if sess.idle != nil {
		sess.idle.Stop()
	}
	kept := slices.DeleteFunc(u.sessions[sess.key], func(other *openAIWSUpgradeSession) bool { return other == sess })
	if len(kept) == 0 {
		delete(u.sessions, sess.key)
	} else {
		u.sessions[sess.key] = kept
	}
}

// checkout claims the idle session that suits the turn best, or returns nil when
// the turn should get a connection of its own.
func (u *openAIWSUpgrader) checkout(ctx context.Context, turn *openAIWSUpgradeTurn) *openAIWSUpgradeSession {
	for {
		if ctx.Err() != nil {
			return nil
		}
		u.mu.Lock()
		sess := turn.choose(u.sessions[turn.key])
		if sess == nil {
			u.mu.Unlock()
			return nil
		}
		if wait := sess.probe; wait != nil {
			u.mu.Unlock()
			select {
			case <-wait:
				continue // reselect under lock, including the explicit parent check
			case <-ctx.Done():
				return nil
			}
		}
		sess.busy = true
		if sess.idle != nil {
			sess.idle.Stop()
		}
		idleFor := time.Since(sess.lastUsed)
		u.mu.Unlock()

		alive := idleFor < openAIWSUpgradeIdleTTL && time.Since(sess.createdAt) < openAIWSUpgradeMaxAge
		for drained := false; alive && !drained; {
			select {
			case frame := <-sess.frames: // between turns only a close or a side-channel event can arrive
				alive = frame.err == nil
			default:
				drained = true
			}
		}
		if alive && idleFor > openAIWSUpgradePingAfter && time.Since(sess.lastPong) > time.Second {
			pingCtx, cancel := context.WithTimeout(ctx, openAIWSUpgradePingTimeout)
			alive = sess.conn.Ping(pingCtx) == nil
			cancel()
		}
		if alive {
			return sess
		}
		u.release(sess, false)
	}
}

func (u *openAIWSUpgrader) release(sess *openAIWSUpgradeSession, keep bool) {
	u.mu.Lock()
	if keep = keep && sess.key != ""; keep {
		sess.busy, sess.lastUsed = false, time.Now()
		sess.lastPong, sess.idlePongs = time.Time{}, 0
		u.armIdleLocked(sess)
	} else {
		u.removeLocked(sess)
	}
	u.mu.Unlock()
	if !keep {
		closeOpenAIWSUpgradeSession(sess)
	}
}

var errOpenAIWSUpgradeBodyClosed = errors.New("openai ws upgrade body closed")

// next returns the next protocol event. codex.* side-channel events have no
// HTTP SSE counterpart and are skipped.
func (sess *openAIWSUpgradeSession) next(ctx context.Context, closed <-chan struct{}) ([]byte, string, time.Time, error) {
	for {
		select {
		case frame := <-sess.frames:
			if frame.err != nil {
				return nil, "", time.Time{}, frame.err
			}
			eventType := gjson.GetBytes(frame.data, "type").String()
			if eventType == "" || strings.HasPrefix(eventType, "codex.") {
				continue
			}
			return frame.data, eventType, frame.arrived, nil
		case <-ctx.Done():
			return nil, "", time.Time{}, ctx.Err()
		case <-closed:
			return nil, "", time.Time{}, errOpenAIWSUpgradeBodyClosed
		}
	}
}

type openAIWSUpgradeTurn struct {
	omitted     wsOmitted
	ref         string
	scopedAstra bool
	memoItems   int
	prefix      *wsHistoryPrefix
	parent      string // explicit state must never be attached to a sibling branch
	key         string
	fields      map[string]json.RawMessage
	input       []json.RawMessage
	options     openAIWSUpgradeMembers
	items       [][sha256.Size]byte // nil: this request can neither use nor seed increments
}

// openAIWSUpgradeVolatileFields do not shape the model context, or are written
// per frame.
var openAIWSUpgradeVolatileFields = []string{"type", "input", "stream", "stream_options", "client_metadata"}

type openAIWSUpgradeScopeKey struct{}

// An authenticated principal is mandatory. Multiplexing gateways can carry a
// user discriminator even when account affinity is off. Like Session-Id, it
// only splits sockets inside a principal, never grants access or changes routing.
// Keep this local to the transport; never send an internal identity upstream.
func scopeOpenAIWSUpgrade(req *http.Request, c *gin.Context) *http.Request {
	scope := ""
	if c != nil && c.Request != nil {
		req = req.WithContext(context.WithValue(req.Context(), wsTurnRefKey{}, wsTurnRef(c.Request.Context())))
		if key := getAPIKeyFromContext(c); key != nil {
			if principal := openAIRelayPrincipal(c.Request.Context(), key.UserID, key.ID); principal != "" {
				encoded, _ := json.Marshal([]string{principal, c.GetHeader("Session-Id"), c.GetHeader(AccountAffinityHeader)})
				digest := sha256.Sum256(encoded)
				scope = fmt.Sprintf("%x", digest)
			}
		}
	}
	return req.WithContext(context.WithValue(req.Context(), openAIWSUpgradeScopeKey{}, scope))
}

func (u *openAIWSUpgrader) parseUpgradeTurn(req *http.Request, accountID int64, route string) (*openAIWSUpgradeTurn, error) {
	reader, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	turn := &openAIWSUpgradeTurn{scopedAstra: astraPersistentWS(req)}
	turn.omitted, _ = req.Context().Value(wsOmittedKey{}).(wsOmitted)
	turn.ref, _ = req.Context().Value(wsTurnRefKey{}).(string)
	if err := json.NewDecoder(reader).Decode(&turn.fields); err != nil {
		return nil, err
	}
	if turn.fields == nil {
		return nil, errors.New("invalid Responses object")
	}
	turn.fields["type"], turn.fields["stream"] = json.RawMessage(`"response.create"`), json.RawMessage(`true`)
	// The socket handshake is shared by multiple turns. Mirror only the
	// known capability, never client-supplied virtual headers or identities.
	lite := isOpenAIResponsesLiteHeader(req.Header.Get(responsesLiteHeader))
	if lite {
		meta := turn.fields["client_metadata"]
		if len(meta) == 0 || gjson.ParseBytes(meta).Type == gjson.Null {
			meta = json.RawMessage(`{}`)
		}
		if !gjson.ParseBytes(meta).IsObject() {
			return nil, errors.New("invalid Responses client_metadata")
		}
		if !gjson.GetBytes(meta, responsesLiteWSMetadataKey).Exists() {
			patched, err := sjson.SetBytes(meta, responsesLiteWSMetadataKey, "true")
			if err != nil {
				return nil, err
			}
			turn.fields["client_metadata"] = patched
		}
	}
	var conversation string
	_ = json.Unmarshal(turn.fields["prompt_cache_key"], &conversation)
	if conversation == "" {
		conversation = req.Header.Get("Session_id")
	}
	if conversation == "" {
		return turn, nil
	}
	// Credentials, endpoint and client session are part of the handshake, so a
	// request that differs in any of them needs its own connection.
	scope, _ := req.Context().Value(openAIWSUpgradeScopeKey{}).(string)
	if scope == "" {
		return turn, nil
	}
	encoded, _ := json.Marshal([]string{req.URL.String(), req.Header.Get("Authorization"), req.Header.Get("Session_id"), conversation, scope, route, strconv.FormatBool(lite)})
	identity := sha256.Sum256(encoded)
	turn.key = strconv.FormatInt(accountID, 10) + "|" + string(identity[:])
	_ = json.Unmarshal(turn.fields["previous_response_id"], &turn.parent)
	if turn.fields["previous_response_id"] != nil || turn.fields["conversation"] != nil ||
		json.Unmarshal(turn.fields["input"], &turn.input) != nil {
		return turn, nil // the provider already owns this conversation's state
	}
	turn.options = make(openAIWSUpgradeMembers, len(turn.fields))
	for name, value := range turn.fields {
		if !slices.Contains(openAIWSUpgradeVolatileFields, name) {
			turn.options[name] = sha256.Sum256(value)
		}
	}
	items := make([][sha256.Size]byte, len(turn.input))
	prefix, start := u.reuseHistory(turn, items)
	turn.memoItems = start
	for i := start; i < len(turn.input); i++ {
		item, err := decodeOpenAIWSUpgradeItem(turn.input[i])
		if err != nil {
			return turn, nil
		}
		if items[i], err = digestOpenAIWSUpgradeJSON(item); err != nil {
			return turn, nil
		}
	}
	if prefix != nil {
		prefix.items = slices.Clone(items[:min(len(items), wsHistoryMaxItems)])
		turn.prefix = prefix
	}
	turn.items = items
	return turn, nil
}

// extends reports whether the request strictly continues the session's last response.
func (t *openAIWSUpgradeTurn) extends(sess *openAIWSUpgradeSession) bool {
	known := t.prefixLen(sess)
	if known < 0 || t.items == nil || sess.responseID == "" || len(t.items) <= known || !maps.Equal(t.options, sess.options) {
		return false
	}
	if known != len(sess.items) {
		known = len(sess.items) - len(sess.answer)
	}
	return slices.Equal(t.items[:known], sess.items[:known])
}

// choose picks an idle session: the one with the longest history this request
// extends, else one whose last request it repeats or continues in another way.
// Any other session belongs to a different branch and is only taken over when
// the conversation may not open more connections. An explicit parent must match exactly;
// other opaque requests can reuse the most recently active connection.
func (t *openAIWSUpgradeTurn) choose(sessions []*openAIWSUpgradeSession) (best *openAIWSUpgradeSession) {
	if t.parent != "" {
		for _, sess := range sessions {
			if !sess.busy && (sess.lastID == t.parent || sess.responseID == t.parent) {
				return sess
			}
		}
		return nil
	}
	bestExtends, bestKnown := false, 0
	for _, sess := range sessions {
		if sess.busy {
			continue
		}
		if t.items == nil {
			if best == nil || sess.lastUsed.After(best.lastUsed) {
				best = sess
			}
			continue
		}
		extends, known := t.extends(sess), len(sess.items)
		if !extends {
			known -= len(sess.answer)
			if known == 0 || len(t.items) < known || !slices.Equal(t.items[:known], sess.items[:known]) {
				continue
			}
		}
		if best == nil || (extends && !bestExtends) || (extends == bestExtends && known > bestKnown) {
			best, bestExtends, bestKnown = sess, extends, known
		}
	}
	if best == nil && len(sessions) >= openAIWSUpgradeMaxPerKey {
		best = longestIdleOpenAIWSUpgradeSession(sessions)
	}
	return best
}

// changed names what kept a request from extending the session. It is logged, so
// it carries item types and member names only.
func (t *openAIWSUpgradeTurn) changed(sess *openAIWSUpgradeSession) string {
	if t.items == nil || sess.responseID == "" || t.extends(sess) {
		return ""
	}
	if !maps.Equal(t.options, sess.options) {
		return "options:" + differingOpenAIWSUpgradeMembers(t.options, sess.options)
	}
	for i, known := range sess.items {
		if i >= len(t.items) {
			break
		}
		if t.items[i] == known {
			continue
		}
		asked := len(sess.items) - len(sess.answer)
		if i < asked {
			break
		}
		item, err := decodeOpenAIWSUpgradeItem(t.input[i])
		if err != nil {
			break
		}
		kind, _ := item["type"].(string)
		return "answer:" + openAIWSUpgradeLabel(kind) + ":" + differingOpenAIWSUpgradeMembers(digestOpenAIWSUpgradeMembers(item), sess.answer[i-asked])
	}
	return "history"
}

// These labels are printed to operational logs. Arbitrary client-controlled
// member names and type strings may contain user content or control bytes.
func openAIWSUpgradeLabel(s string) string {
	switch s {
	case "message", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output",
		"tool_search_call", "tool_search_output", "local_shell_call", "web_search_call", "image_generation_call",
		"item_reference", "type", "role", "name", "phase", "content", "output", "arguments", "call_id",
		"action", "reasoning", "encrypted_content", "summary", "model", "instructions", "tools", "tool_choice",
		"max_output_tokens", "parallel_tool_calls", "store", "temperature", "text", "top_p", "include",
		"prompt_cache_key", "prompt_cache_retention", "service_tier", "truncation", "metadata":
		return s
	default:
		return "other"
	}
}

func differingOpenAIWSUpgradeMembers(a, b openAIWSUpgradeMembers) string {
	var names []string
	for name, digest := range a {
		if other, ok := b[name]; !ok || other != digest {
			names = append(names, name)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	for i, name := range names {
		names[i] = openAIWSUpgradeLabel(name)
	}
	slices.Sort(names)
	joined := strings.Join(slices.Compact(names), ",")
	return joined[:min(len(joined), 120)]
}

// decodeOpenAIWSUpgradeItem reduces a conversation item to what identifies it. A
// client echoes output items back without server-assigned id/status and without
// empty members, and Codex also leaves out the sealed forms of a call or message
// for providers other than OpenAI, so those are ignored on both sides. Anything
// else that differs yields another digest and therefore a full request.
func decodeOpenAIWSUpgradeItem(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var item map[string]any
	if err := decoder.Decode(&item); err != nil {
		return nil, err
	}
	if item == nil {
		return nil, errors.New("null Responses item")
	}
	// A declaration is opaque for prefix matching. For example, an
	// explicit null default must not compare equal to no default.
	if item["type"] == "additional_tools" || item["type"] == responsesConfigurationUpdate {
		return item, nil
	}
	if item["type"] == nil && item["role"] != nil {
		item["type"] = "message"
	}
	switch item["type"] {
	case "message", "reasoning", "function_call", "custom_tool_call", "tool_search_call", "local_shell_call", "web_search_call", "image_generation_call", "function_call_output", "custom_tool_call_output", "tool_search_output":
		delete(item, "id")
	}
	delete(item, "status")
	delete(item, "internal_chat_message_metadata_passthrough")
	// A client can omit the sealed copy of a visible message or call.
	// Never collapse distinct opaque items with no corresponding visible data.
	visible := false
	switch item["type"] {
	case "message":
		switch v := item["content"].(type) {
		case []any:
			visible = len(v) > 0
		case string:
			visible = v != ""
		}
	case "function_call", "tool_search_call":
		visible = item["arguments"] != nil
	case "custom_tool_call":
		visible = item["input"] != nil
	case "local_shell_call", "web_search_call":
		visible = item["action"] != nil
	case "image_generation_call":
		visible = item["result"] != nil
	}
	if visible {
		delete(item, "encrypted_function_args")
		delete(item, "encrypted_content")
	}
	dropEmptyJSONMembers(item)
	return item, nil
}

func digestOpenAIWSUpgradeJSON(value any) ([sha256.Size]byte, error) {
	encoded, err := json.Marshal(value)
	return sha256.Sum256(encoded), err
}

func digestOpenAIWSUpgradeMembers(item map[string]any) openAIWSUpgradeMembers {
	members := make(openAIWSUpgradeMembers, len(item))
	for name, value := range item {
		members[name], _ = digestOpenAIWSUpgradeJSON(value)
	}
	return members
}

// answered applies to an output item what request normalization does to its echo,
// which may drop the item altogether.
func (t *openAIWSUpgradeTurn) answered(raw string) (items []map[string]any, err error) {
	body, _, err := normalizeOpenAIAPIKeyStoreFalseReasoningReplay([]byte(`{"input":[`+raw+`]}`), string(t.fields["store"]) == "false")
	if err != nil {
		return nil, err
	}
	if body, _, err = sanitizeOpenAIResponsesInputItemIDs(body); err != nil {
		return nil, err
	}
	for _, echo := range gjson.GetBytes(body, "input").Array() {
		item, err := decodeOpenAIWSUpgradeItem([]byte(echo.Raw))
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func dropEmptyJSONMembers(value any) {
	switch v := value.(type) {
	case map[string]any:
		for name, member := range v {
			dropEmptyJSONMembers(member)
			if list, ok := member.([]any); member == nil || (ok && len(list) == 0) {
				delete(v, name)
			}
		}
	case []any:
		for _, member := range v {
			dropEmptyJSONMembers(member)
		}
	}
}

// frame encodes the turn for sess: the new items only when the request strictly
// extends what the connection's last response already contains.
func (t *openAIWSUpgradeTurn) frame(sess *openAIWSUpgradeSession) (frame []byte, incremental bool, err error) {
	if t.extends(sess) {
		fields := make(map[string]json.RawMessage, len(t.fields)+1)
		for name, value := range t.fields {
			fields[name] = value
		}
		if fields["input"], err = marshalOpenAIUpstreamJSON(t.input[t.prefixLen(sess):]); err != nil {
			return nil, false, err
		}
		if fields["previous_response_id"], err = json.Marshal(sess.responseID); err != nil {
			return nil, false, err
		}
		frame, err = marshalOpenAIUpstreamJSON(fields)
		return frame, true, err
	}
	frame, err = marshalOpenAIUpstreamJSON(t.fields)
	return frame, false, err
}

// openAIWSUpgradeBody renders one WebSocket turn as an SSE stream.
type openAIWSUpgradeBody struct {
	incremental   bool
	direct        bool
	timing        wsTurnTiming
	hasLocalState bool
	ctx           context.Context
	upgrader      *openAIWSUpgrader
	sess          *openAIWSUpgradeSession
	turn          *openAIWSUpgradeTurn
	pending       []byte
	outputs       [][sha256.Size]byte
	answer        []openAIWSUpgradeMembers
	doneCount     int
	shape         wsTurnShape
	opaque        bool // an output item could not be identified
	ended         bool
	finish        sync.Once
	closed        chan struct{}
}

func (b *openAIWSUpgradeBody) Read(p []byte) (int, error) {
	if len(b.pending) == 0 {
		if b.ended {
			return 0, io.EOF
		}
		data, eventType, arrived, err := b.sess.next(b.ctx, b.closed)
		if err != nil {
			b.end(false)
			if b.ctx.Err() == nil && !errors.Is(err, errOpenAIWSUpgradeBodyClosed) {
				err = errors.Join(io.ErrUnexpectedEOF, err) // same meaning as a truncated HTTP body
			}
			return 0, err
		}
		b.timing.observe(data, eventType, arrived)
		b.accept(data, eventType)
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *openAIWSUpgradeBody) accept(data []byte, eventType string) {
	if bytes.ContainsAny(data, "\r\n") {
		var compact bytes.Buffer
		if json.Compact(&compact, data) == nil {
			data = compact.Bytes()
		}
	}
	b.pending = make([]byte, 0, len(data)+len(eventType)+20)
	b.pending = append(append(append(b.pending, "event: "...), eventType...), "\ndata: "...)
	b.pending = append(append(b.pending, data...), "\n\n"...)
	switch {
	case eventType == "response.output_item.done":
		raw := gjson.GetBytes(data, "item")
		if !raw.IsObject() {
			b.opaque = true
			break
		}
		b.doneCount++
		// A lone control call may be a legitimate polling action. Record
		// only the shape, never a client-provided name, argument or result.
		b.shape.add(raw)
		b.hasLocalState = b.hasLocalState || wsLocalReasoning(raw)
		items, err := b.turn.answered(raw.Raw)
		b.opaque = b.opaque || err != nil
		for _, item := range items {
			digest, err := digestOpenAIWSUpgradeJSON(item)
			b.opaque = b.opaque || err != nil
			b.outputs, b.answer = append(b.outputs, digest), append(b.answer, digestOpenAIWSUpgradeMembers(item))
		}
	case eventType == "response.completed":
		b.ended = true
		b.sess.lastID = gjson.GetBytes(data, "response.id").String()
		// A final-only answer can contain output absent from the incremental
		// event stream. Do not silently duplicate it in a later delta.
		if n := gjson.GetBytes(data, "response.output.#"); n.Exists() && int(n.Int()) != b.doneCount {
			b.opaque = true
		}
		if status := gjson.GetBytes(data, "response.status").String(); status != "" && status != "completed" {
			b.opaque = true
		}
		b.trackControlTurns(data)
		b.sess.responseID = ""
		b.sess.bridge = nil
		b.sess.omitted = b.turn.omitted
		b.sess.items, b.sess.answer, b.sess.options = nil, nil, nil
		if id := b.sess.lastID; id != "" && b.turn.items != nil && !b.opaque {
			b.sess.responseID, b.sess.options = id, b.turn.options
			b.sess.bridge = b.turnBridge(data)
			b.sess.items, b.sess.answer = append(slices.Clone(b.turn.items), b.outputs...), b.answer
		}
		b.sess.warm = b.keepToolTransport(data)
		b.end(true)
	case eventType == "error" || isOpenAIWSTerminalEvent(eventType):
		if b.turn.scopedAstra && eventType == "response.incomplete" {
			slog.Info("openai_ws_astra_incomplete", "request_ref", b.turn.ref, "account_id", b.sess.accountID, "interrupted", astraInterrupted(data), "has_1ms", b.shape.hasShortSleep)
		}
		b.ended = true
		b.end(false)
	}
}

func (b *openAIWSUpgradeBody) end(keep bool) {
	b.finish.Do(func() { b.upgrader.release(b.sess, keep) })
}

// Close before the terminal event abandons the connection: its remaining
// events belong to this turn and must never reach another one.
func (b *openAIWSUpgradeBody) Close() error {
	b.finish.Do(func() {
		close(b.closed)
		b.upgrader.release(b.sess, false)
	})
	return nil
}

func openAIWSUpgradeResponseHeader(handshake http.Header) http.Header {
	header := handshake.Clone()
	if header == nil {
		header = make(http.Header)
	}
	for name := range header {
		if lower := strings.ToLower(name); lower == "connection" || lower == "upgrade" || lower == "content-length" ||
			strings.HasPrefix(lower, "sec-websocket-") {
			delete(header, name)
		}
	}
	return header
}

// openAIWSUpgradeRefusals are the close reasons a gateway gives while it still
// looks for capacity, before it forwards the request to anyone. The same close
// status also ends turns that are already running (a lost lease, a preempted
// session), so any other reason leaves the outcome unknown.
var openAIWSUpgradeRefusals = []string{
	"no available account",
	"account is busy, please retry later",
	"too many concurrent requests, please retry later",
	"upstream websocket connect timeout",
	"upstream websocket is busy, please retry later",
}

var openAIWSUpgradeRefusal = []byte(`{"type":"error","status":503,"error":{"type":"server_error","code":"websocket_try_again_later","message":"Upstream has no capacity for this request"}}`)

// openAIWSUpgradeRefused reports whether the provider closed the connection
// instead of starting the turn, so that another account may serve it.
func openAIWSUpgradeRefused(err error) bool {
	var closed coderws.CloseError
	return errors.As(err, &closed) && closed.Code == coderws.StatusTryAgainLater && slices.Contains(openAIWSUpgradeRefusals, closed.Reason)
}

// openAIWSUpgradeErrorResponse restores the HTTP error a rejected turn stands for.
func openAIWSUpgradeErrorResponse(req *http.Request, event []byte) *http.Response {
	status := int(gjson.GetBytes(event, "status").Int())
	if status < 400 || status > 599 {
		status = int(gjson.GetBytes(event, "status_code").Int())
	}
	if status < 400 || status > 599 {
		status = openAIWSErrorHTTPStatus(event)
	}
	header := http.Header{"Content-Type": {"application/json"}}
	gjson.GetBytes(event, "headers").ForEach(func(name, value gjson.Result) bool {
		if value.Type == gjson.String || value.Type == gjson.Number {
			header.Set(name.String(), value.String())
		}
		return true
	})
	return &http.Response{Status: strconv.Itoa(status) + " " + http.StatusText(status), StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: openAIWSUpgradeResponseHeader(header), Body: io.NopCloser(bytes.NewReader(event)), ContentLength: int64(len(event)), Request: req}
}
