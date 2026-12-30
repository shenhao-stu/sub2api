package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Some Responses providers answer large HTTP requests with 426 and accept them
// only over Responses WebSocket v2. This file changes the transport and nothing
// else: a WebSocket turn is presented to the caller as an ordinary SSE
// *http.Response, so failover, keepalive, first-output deadlines and usage
// accounting remain the single HTTP implementation.
//
// One connection is kept per conversation. When the next request provably
// extends the previous one, only the new input items are sent together with
// previous_response_id; in every other case the full request is sent.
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
	openAIWSUpgradeErrorBodyLimit  = 64 << 10
	openAIWSUpgradeRejectedRetries = 2
)

type openAIWSUpgrader struct {
	mu       sync.Mutex
	learned  map[int64]openAIWSUpgradeLearned
	sessions map[string]*openAIWSUpgradeSession
}

type openAIWSUpgradeLearned struct {
	minBytes     int
	until        time.Time
	blockedUntil time.Time
}

type openAIWSUpgradeFrame struct {
	data []byte
	err  error
}

// openAIWSUpgradeSession is owned by one turn while busy; its conversation
// state is only touched by that owner.
type openAIWSUpgradeSession struct {
	key       string // empty: never reused
	accountID int64
	conn      openAIWSClientConn
	frames    chan openAIWSUpgradeFrame
	stop      context.CancelFunc
	createdAt time.Time

	busy     bool
	lastUsed time.Time
	idle     *time.Timer

	responseID string
	options    [sha256.Size]byte
	items      [][sha256.Size]byte
}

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
	turn, err := newOpenAIWSUpgradeTurn(req, account.ID)
	if err != nil {
		return nil, false, err
	}
	ctx, u, started := req.Context(), &s.openaiWSUpgrade, time.Now()
	sess := u.checkout(ctx, turn.key)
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
		first, eventType, err := sess.next(ctx, nil)
		if err != nil {
			u.release(sess, false)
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
		slog.Info("openai_ws_upgrade_turn", "account_id", account.ID, "body_bytes", req.ContentLength,
			"sent_bytes", len(frame), "incremental", incremental, "connection_reused", reused,
			"first_event_ms", time.Since(started).Milliseconds())
		body := &openAIWSUpgradeBody{ctx: ctx, upgrader: u, sess: sess, turn: turn, closed: make(chan struct{})}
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
			case sess.frames <- openAIWSUpgradeFrame{data, err}:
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

// store makes a dialed session reusable when its conversation has no live
// session and the account has room.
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
	if u.sessions[key] != nil {
		return
	}
	count := 0
	for _, other := range u.sessions {
		if other.accountID != sess.accountID {
			continue
		}
		count++
		if !other.busy && (evicted == nil || other.lastUsed.Before(evicted.lastUsed)) {
			evicted = other
		}
	}
	if count < openAIWSUpgradeMaxPerAccount {
		evicted = nil
	} else if evicted == nil {
		return
	} else {
		u.removeLocked(evicted)
	}
	if u.sessions == nil {
		u.sessions = make(map[string]*openAIWSUpgradeSession)
	}
	sess.key = key
	u.sessions[key] = sess
}

func (u *openAIWSUpgrader) removeLocked(sess *openAIWSUpgradeSession) {
	if sess.idle != nil {
		sess.idle.Stop()
	}
	if u.sessions[sess.key] == sess {
		delete(u.sessions, sess.key)
	}
}

// checkout claims the idle session of a conversation, or returns nil.
func (u *openAIWSUpgrader) checkout(ctx context.Context, key string) *openAIWSUpgradeSession {
	u.mu.Lock()
	sess := u.sessions[key]
	if sess == nil || sess.busy {
		u.mu.Unlock()
		return nil
	}
	sess.busy = true
	if sess.idle != nil {
		sess.idle.Stop()
	}
	idleFor := time.Since(sess.lastUsed)
	u.mu.Unlock()

	alive := time.Since(sess.createdAt) < openAIWSUpgradeMaxAge
	for drained := false; alive && !drained; {
		select {
		case frame := <-sess.frames: // between turns only a close or a side-channel event can arrive
			alive = frame.err == nil
		default:
			drained = true
		}
	}
	if alive && idleFor > openAIWSUpgradePingAfter {
		pingCtx, cancel := context.WithTimeout(ctx, openAIWSUpgradePingTimeout)
		alive = sess.conn.Ping(pingCtx) == nil
		cancel()
	}
	if !alive {
		u.release(sess, false)
		return nil
	}
	return sess
}

func (u *openAIWSUpgrader) release(sess *openAIWSUpgradeSession, keep bool) {
	u.mu.Lock()
	if keep = keep && sess.key != ""; keep {
		sess.busy, sess.lastUsed = false, time.Now()
		sess.idle = time.AfterFunc(openAIWSUpgradeIdleTTL, func() { u.expire(sess) })
	} else {
		u.removeLocked(sess)
	}
	u.mu.Unlock()
	if !keep {
		closeOpenAIWSUpgradeSession(sess)
	}
}

func (u *openAIWSUpgrader) expire(sess *openAIWSUpgradeSession) {
	u.mu.Lock()
	expired := !sess.busy && time.Since(sess.lastUsed) >= openAIWSUpgradeIdleTTL && u.sessions[sess.key] == sess
	if expired {
		u.removeLocked(sess)
	}
	u.mu.Unlock()
	if expired {
		closeOpenAIWSUpgradeSession(sess)
	}
}

var errOpenAIWSUpgradeBodyClosed = errors.New("openai ws upgrade body closed")

// next returns the next protocol event. codex.* side-channel events have no
// HTTP SSE counterpart and are skipped.
func (sess *openAIWSUpgradeSession) next(ctx context.Context, closed <-chan struct{}) ([]byte, string, error) {
	for {
		select {
		case frame := <-sess.frames:
			if frame.err != nil {
				return nil, "", frame.err
			}
			eventType := gjson.GetBytes(frame.data, "type").String()
			if eventType == "" || strings.HasPrefix(eventType, "codex.") {
				continue
			}
			return frame.data, eventType, nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-closed:
			return nil, "", errOpenAIWSUpgradeBodyClosed
		}
	}
}

type openAIWSUpgradeTurn struct {
	key     string
	fields  map[string]json.RawMessage
	input   []json.RawMessage
	options [sha256.Size]byte
	items   [][sha256.Size]byte // nil: this request can neither use nor seed increments
}

// openAIWSUpgradeVolatileFields do not shape the model context, or are written
// per frame.
var openAIWSUpgradeVolatileFields = []string{"type", "input", "stream", "stream_options", "client_metadata"}

func newOpenAIWSUpgradeTurn(req *http.Request, accountID int64) (*openAIWSUpgradeTurn, error) {
	reader, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	turn := &openAIWSUpgradeTurn{}
	if err := json.NewDecoder(reader).Decode(&turn.fields); err != nil {
		return nil, err
	}
	turn.fields["type"], turn.fields["stream"] = json.RawMessage(`"response.create"`), json.RawMessage(`true`)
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
	identity := sha256.Sum256([]byte(strings.Join([]string{req.URL.String(), req.Header.Get("Authorization"), req.Header.Get("Session_id"), conversation}, "\x00")))
	turn.key = strconv.FormatInt(accountID, 10) + "|" + string(identity[:])
	if turn.fields["previous_response_id"] != nil || turn.fields["conversation"] != nil ||
		json.Unmarshal(turn.fields["input"], &turn.input) != nil {
		return turn, nil // the provider already owns this conversation's state
	}
	options := make(map[string]json.RawMessage, len(turn.fields))
	for name, value := range turn.fields {
		if !slices.Contains(openAIWSUpgradeVolatileFields, name) {
			options[name] = value
		}
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		return nil, err
	}
	turn.options = sha256.Sum256(encoded)
	items := make([][sha256.Size]byte, len(turn.input))
	for i, item := range turn.input {
		if items[i], err = openAIWSUpgradeItemDigest(item); err != nil {
			return turn, nil
		}
	}
	turn.items = items
	return turn, nil
}

// openAIWSUpgradeItemDigest identifies a conversation item by its content. A
// client echoes output items back without server-assigned id/status and without
// empty members, so those are ignored on both sides. Anything else that differs
// yields another digest and therefore a full request.
func openAIWSUpgradeItemDigest(raw []byte) (digest [sha256.Size]byte, err error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var item map[string]any
	if err = decoder.Decode(&item); err != nil {
		return digest, err
	}
	if item["type"] == nil && item["role"] != nil {
		item["type"] = "message"
	}
	if item["type"] != "item_reference" {
		delete(item, "id")
	}
	delete(item, "status")
	delete(item, "internal_chat_message_metadata_passthrough")
	dropEmptyJSONMembers(item)
	encoded, err := json.Marshal(item)
	return sha256.Sum256(encoded), err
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
	known := len(sess.items)
	if t.items != nil && sess.responseID != "" && sess.options == t.options &&
		len(t.items) > known && slices.Equal(t.items[:known], sess.items) {
		fields := make(map[string]json.RawMessage, len(t.fields)+1)
		for name, value := range t.fields {
			fields[name] = value
		}
		if fields["input"], err = marshalOpenAIUpstreamJSON(t.input[known:]); err != nil {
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
	ctx      context.Context
	upgrader *openAIWSUpgrader
	sess     *openAIWSUpgradeSession
	turn     *openAIWSUpgradeTurn
	pending  []byte
	outputs  [][sha256.Size]byte
	opaque   bool // an output item could not be identified
	ended    bool
	finish   sync.Once
	closed   chan struct{}
}

func (b *openAIWSUpgradeBody) Read(p []byte) (int, error) {
	if len(b.pending) == 0 {
		if b.ended {
			return 0, io.EOF
		}
		data, eventType, err := b.sess.next(b.ctx, b.closed)
		if err != nil {
			b.end(false)
			if b.ctx.Err() == nil && !errors.Is(err, errOpenAIWSUpgradeBodyClosed) {
				err = errors.Join(io.ErrUnexpectedEOF, err) // same meaning as a truncated HTTP body
			}
			return 0, err
		}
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
		digest, err := openAIWSUpgradeItemDigest([]byte(gjson.GetBytes(data, "item").Raw))
		b.opaque = b.opaque || err != nil
		b.outputs = append(b.outputs, digest)
	case eventType == "response.completed":
		b.ended = true
		b.sess.responseID = ""
		if id := gjson.GetBytes(data, "response.id").String(); id != "" && b.turn.items != nil && !b.opaque {
			b.sess.responseID, b.sess.options = id, b.turn.options
			b.sess.items = append(slices.Clone(b.turn.items), b.outputs...)
		}
		b.end(true)
	case eventType == "error" || isOpenAIWSTerminalEvent(eventType):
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
