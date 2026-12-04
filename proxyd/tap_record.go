package proxyd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Everything in this file runs on the tap goroutine.

const (
	tapRecordVersion = 1
	// tapShortScalarBytes: a JSON string, number, boolean or null of at most
	// this many bytes is always recorded as is, in every mode but none.
	tapShortScalarBytes = 256
)

var tapJSONNull = json.RawMessage("null")

type tapEnvelope struct {
	V int    `json:"v"`
	K string `json:"k"`
	I string `json:"i"`
	B int64  `json:"b"`
	S uint64 `json:"s"`
	T int64  `json:"t_ns"`
}

type tapStartRecord struct {
	tapEnvelope
	Version string         `json:"version"`
	Tap     tapSettingsDoc `json:"tap"`
}

// tapSettingsDoc is the start record's summary of the effective settings. It
// deliberately has no sink URL or anything else that could carry a secret.
type tapSettingsDoc struct {
	RequestMethods     []string `json:"request_methods"`
	ClientAttempts     bool     `json:"client_attempts"`
	PollerAttempts     bool     `json:"poller_attempts"`
	Consensus          bool     `json:"consensus"`
	ParamsMode         string   `json:"params_mode"`
	ResultMode         string   `json:"result_mode"`
	MaxBodyBytes       int      `json:"max_body_bytes"`
	QueueMaxRecords    int      `json:"queue_max_records"`
	QueueMaxBytes      int64    `json:"queue_max_bytes"`
	BatchMaxRecords    int      `json:"batch_max_records"`
	BatchMaxBytes      int      `json:"batch_max_bytes"`
	FlushIntervalNs    int64    `json:"flush_interval_ns"`
	HeartbeatInterval  int64    `json:"heartbeat_interval_ns"`
	SinkTimeoutNs      int64    `json:"sink_timeout_ns"`
	RetryMaxAttempts   int      `json:"retry_max_attempts"`
	RetryMaxDurationNs int64    `json:"retry_max_duration_ns"`
	Gzip               bool     `json:"gzip"`
}

func (t *Tap) settingsDoc() tapSettingsDoc {
	methods := t.cfg.requestMethods
	if methods == nil {
		methods = []string{}
	}
	return tapSettingsDoc{
		RequestMethods:     methods,
		ClientAttempts:     t.cfg.clientAttempts,
		PollerAttempts:     t.cfg.pollerAttempts,
		Consensus:          t.cfg.consensus,
		ParamsMode:         t.cfg.paramsMode.String(),
		ResultMode:         t.cfg.resultMode.String(),
		MaxBodyBytes:       t.cfg.maxBodyBytes,
		QueueMaxRecords:    t.cfg.queueMaxRecords,
		QueueMaxBytes:      t.cfg.queueMaxBytes,
		BatchMaxRecords:    t.cfg.batchMaxRecords,
		BatchMaxBytes:      t.cfg.batchMaxBytes,
		FlushIntervalNs:    int64(t.cfg.flushInterval),
		HeartbeatInterval:  int64(t.cfg.heartbeatInterval),
		SinkTimeoutNs:      int64(t.cfg.sinkTimeout),
		RetryMaxAttempts:   t.cfg.retryMaxAttempts,
		RetryMaxDurationNs: int64(t.cfg.retryMaxDuration),
		Gzip:               t.cfg.gzip,
	}
}

type tapGapRecord struct {
	tapEnvelope
	Dropped  uint64            `json:"dropped"`
	FirstSeq uint64            `json:"first_seq"`
	LastSeq  uint64            `json:"last_seq"`
	FromNs   int64             `json:"from_ns"`
	ToNs     int64             `json:"to_ns"`
	Reasons  map[string]uint64 `json:"reasons"`
}

type tapBatchPos struct {
	N   int `json:"n"`
	Idx int `json:"idx"`
}

type tapTxDoc struct {
	Hash    string   `json:"hash,omitempty"`
	Hashes  []string `json:"hashes,omitempty"`
	Outcome string   `json:"outcome"`
	Reject  string   `json:"reject,omitempty"`
}

type tapRequestRecord struct {
	tapEnvelope
	RecvNs    int64           `json:"recv_ns"`
	DoneNs    int64           `json:"done_ns"`
	ReqID     string          `json:"req_id"`
	Transport string          `json:"transport"`
	Auth      string          `json:"auth"`
	Batch     *tapBatchPos    `json:"batch,omitempty"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	ServedBy  string          `json:"served_by"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     json.RawMessage `json:"error,omitempty"`
	Tx        *tapTxDoc       `json:"tx,omitempty"`
}

type tapCall struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type tapAttemptRecord struct {
	tapEnvelope
	StartNs    int64     `json:"start_ns"`
	DurNs      int64     `json:"dur_ns"`
	Backend    string    `json:"backend"`
	Group      string    `json:"group"`
	Source     string    `json:"source"`
	ReqID      string    `json:"req_id"`
	HTTPStatus int       `json:"http_status"`
	Calls      []tapCall `json:"calls"`
	Err        string    `json:"err,omitempty"`
}

type tapConsensusRecord struct {
	tapEnvelope
	Group      string   `json:"group"`
	Latest     uint64   `json:"latest"`
	Safe       uint64   `json:"safe"`
	Finalized  uint64   `json:"finalized"`
	LatestHash string   `json:"latest_hash,omitempty"`
	Healthy    []string `json:"healthy"`
}

func (t *Tap) envelope(kind string, seq uint64, ns int64) tapEnvelope {
	return tapEnvelope{V: tapRecordVersion, K: kind, I: t.cfg.instance, B: t.boot, S: seq, T: ns}
}

// eventRecord turns an event into the value to encode. It does all the
// parsing and hashing the request path deferred.
func (t *Tap) eventRecord(ev *tapEvent, seq uint64) (string, any) {
	env := func(kind string) tapEnvelope { return t.envelope(kind, seq, ev.at.UnixNano()) }
	switch ev.kind {
	case tapEvRequest:
		return "request", t.requestRecord(env("request"), ev)
	case tapEvAttempt:
		return "attempt", t.attemptRecord(env("attempt"), ev)
	case tapEvConsensus:
		healthy := ev.view.healthy
		if healthy == nil {
			healthy = []string{}
		}
		return "consensus", &tapConsensusRecord{
			tapEnvelope: env("consensus"),
			Group:       ev.group,
			Latest:      ev.view.latest,
			Safe:        ev.view.safe,
			Finalized:   ev.view.finalized,
			LatestHash:  ev.view.latestHash,
			Healthy:     healthy,
		}
	default:
		panic("traffic tap: unknown event kind " + strconv.Itoa(int(ev.kind)))
	}
}

func (t *Tap) requestRecord(env tapEnvelope, ev *tapEvent) *tapRequestRecord {
	r := &tapRequestRecord{
		tapEnvelope: env,
		RecvNs:      ev.recv.UnixNano(),
		DoneNs:      ev.r.done.UnixNano(),
		ReqID:       ev.reqID,
		Transport:   ev.transport,
		Auth:        ev.auth,
		Method:      ev.r.method,
		Params:      t.renderRaw(t.cfg.paramsMode, ev.r.params, false),
		ServedBy:    ev.r.servedBy,
	}
	if ev.batchN > 0 {
		r.Batch = &tapBatchPos{N: ev.batchN, Idx: ev.batchIdx}
	}
	submission := isTapSubmissionMethod(ev.r.method)
	var errMsg string
	switch {
	case ev.wholesale != nil:
		r.Error = t.renderError(ev.wholesale)
		errMsg = ev.wholesale.Message
	case ev.res == nil:
	case ev.res.Error != nil:
		r.Error = t.renderError(ev.res.Error)
		errMsg = ev.res.Error.Message
	default:
		r.Result = t.renderValue(t.cfg.resultMode, ev.res.Result, submission)
	}
	if submission {
		tx := &tapTxDoc{Outcome: "forwarded"}
		tx.Hash, tx.Hashes = tapTxHashes(ev.r.method, ev.r.params)
		if !ev.r.forwarded {
			tx.Outcome = "rejected"
			by := ev.r.rejectedBy
			if by == "" {
				by = tapRejectNotForwarded
				if ev.wholesale != nil {
					by = tapRejectWholesale
				}
			}
			tx.Reject = by
			if errMsg != "" {
				tx.Reject += ": " + errMsg
			}
		}
		r.Tx = tx
	}
	return r
}

func (t *Tap) attemptRecord(env tapEnvelope, ev *tapEvent) *tapAttemptRecord {
	r := &tapAttemptRecord{
		tapEnvelope: env,
		StartNs:     ev.start.UnixNano(),
		DurNs:       int64(ev.dur),
		Backend:     ev.backend,
		Group:       ev.group,
		Source:      SourceClient,
		ReqID:       ev.reqID,
		HTTPStatus:  ev.status,
		Calls:       t.attemptCalls(ev.reqBody, ev.resBody),
	}
	if ev.poller {
		r.Source = "poller"
	}
	if ev.err != nil {
		r.Err = ev.err.Error()
	}
	return r
}

type tapWireReq struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	ID     json.RawMessage `json:"id"`
}

type tapWireRes struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// attemptCalls pairs the upstream request elements with the response
// elements, from the raw bytes on the wire.
func (t *Tap) attemptCalls(reqBody, resBody []byte) []tapCall {
	var reqs []tapWireReq
	if IsBatch(reqBody) {
		_ = json.Unmarshal(reqBody, &reqs)
	} else {
		var one tapWireReq
		if json.Unmarshal(reqBody, &one) == nil {
			reqs = []tapWireReq{one}
		}
	}
	var ress []tapWireRes
	if len(resBody) > 0 {
		if IsBatch(resBody) {
			_ = json.Unmarshal(resBody, &ress)
		} else {
			var one tapWireRes
			if json.Unmarshal(resBody, &one) == nil {
				ress = []tapWireRes{one}
			}
		}
	}
	byID := make(map[string]int, len(ress))
	for i := range ress {
		byID[string(ress[i].ID)] = i
	}
	calls := make([]tapCall, len(reqs))
	for i, q := range reqs {
		c := tapCall{Method: q.Method, Params: t.renderRaw(t.cfg.paramsMode, q.Params, false)}
		j, ok := byID[string(q.ID)]
		if !ok && len(reqs) == 1 && len(ress) == 1 {
			j, ok = 0, true
		}
		if ok {
			res := ress[j]
			switch {
			case len(res.Error) > 0 && !bytes.Equal(res.Error, tapJSONNull):
				c.Error = t.renderRaw(tapBodyFull, res.Error, false)
			case res.Result != nil:
				c.Result = t.renderRaw(t.cfg.resultMode, res.Result, isTapSubmissionMethod(q.Method))
			}
		}
		calls[i] = c
	}
	return calls
}

func (t *Tap) renderError(e *RPCErr) json.RawMessage {
	b, err := json.Marshal(e)
	if err != nil {
		return nil
	}
	return t.renderRaw(tapBodyFull, b, false)
}

// renderValue renders a decoded value (a result proxyd re-encodes for its
// client). Digests are over json.Marshal of the value, which is the encoding
// the client received for it.
func (t *Tap) renderValue(mode tapBodyMode, v any, forceFull bool) json.RawMessage {
	if mode == tapBodyNone {
		return nil
	}
	switch tv := v.(type) {
	case nil:
		return tapJSONNull
	case json.RawMessage:
		return t.renderRaw(mode, tv, forceFull)
	case map[string]any:
		if mode == tapBodyIdentity && !forceFull {
			if blk := tapBlockFromMap(tv); blk != nil {
				return blk
			}
			b, err := json.Marshal(tv)
			if err != nil {
				return nil
			}
			return t.digest(b)
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return t.renderRaw(mode, b, forceFull)
}

// renderRaw renders JSON bytes according to mode. forceFull records the value
// in full (subject to max_body_bytes) whatever the mode but none.
func (t *Tap) renderRaw(mode tapBodyMode, raw json.RawMessage, forceFull bool) json.RawMessage {
	if mode == tapBodyNone {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if len(raw) <= tapShortScalarBytes && isJSONScalar(raw) {
		return raw
	}
	if forceFull || mode == tapBodyFull {
		if len(raw) <= t.cfg.maxBodyBytes {
			return raw
		}
		return t.digest(raw)
	}
	if raw[0] == '{' {
		if blk := tapBlockFromRaw(raw); blk != nil {
			return blk
		}
	}
	return t.digest(raw)
}

func (t *Tap) digest(b []byte) json.RawMessage {
	sum := sha256.Sum256(b)
	out := make([]byte, 0, 100)
	out = append(out, `{"$sha256":"0x`...)
	out = hex.AppendEncode(out, sum[:])
	out = append(out, `","$bytes":`...)
	out = strconv.AppendInt(out, int64(len(b)), 10)
	out = append(out, '}')
	return out
}

func isJSONScalar(raw []byte) bool {
	switch c := raw[0]; c {
	case '"', '-', 't', 'f', 'n':
		return true
	default:
		return c >= '0' && c <= '9'
	}
}

type tapBlockID struct {
	Number     json.RawMessage `json:"number"`
	Hash       json.RawMessage `json:"hash"`
	ParentHash json.RawMessage `json:"parentHash,omitempty"`
	Timestamp  json.RawMessage `json:"timestamp,omitempty"`
}

func tapBlockFromRaw(raw []byte) json.RawMessage {
	var blk tapBlockID
	if json.Unmarshal(raw, &blk) != nil || !tapPresent(blk.Number) || !tapPresent(blk.Hash) {
		return nil
	}
	return tapBlockDoc(&blk)
}

func tapBlockFromMap(m map[string]any) json.RawMessage {
	number, okN := m["number"]
	hash, okH := m["hash"]
	if !okN || !okH || number == nil || hash == nil {
		return nil
	}
	enc := func(v any) json.RawMessage {
		if v == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return b
	}
	blk := tapBlockID{Number: enc(number), Hash: enc(hash), ParentHash: enc(m["parentHash"]), Timestamp: enc(m["timestamp"])}
	return tapBlockDoc(&blk)
}

func tapPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, tapJSONNull)
}

func tapBlockDoc(blk *tapBlockID) json.RawMessage {
	b, err := json.Marshal(struct {
		Block *tapBlockID `json:"$block"`
	}{blk})
	if err != nil {
		return nil
	}
	return b
}

func isTapSubmissionMethod(method string) bool {
	_, ok := submissionMethods[method]
	return ok
}

// tapTxHashes decodes the transaction hash(es) of a submission from the
// params the client sent. Undecodable payloads yield no hash.
func tapTxHashes(method string, params json.RawMessage) (string, []string) {
	var p []json.RawMessage
	if json.Unmarshal(params, &p) != nil || len(p) == 0 {
		return "", nil
	}
	if method == "eth_sendBundle" {
		var bundle struct {
			Txs []string `json:"txs"`
		}
		if json.Unmarshal(p[0], &bundle) != nil || len(bundle.Txs) == 0 {
			return "", nil
		}
		hashes := make([]string, 0, len(bundle.Txs))
		for _, raw := range bundle.Txs {
			h := tapRawTxHash(raw)
			if h == "" {
				return "", nil
			}
			hashes = append(hashes, h)
		}
		return "", hashes
	}
	var raw string
	if json.Unmarshal(p[0], &raw) != nil {
		return "", nil
	}
	return tapRawTxHash(raw), nil
}

func tapRawTxHash(rawHex string) string {
	var data hexutil.Bytes
	if data.UnmarshalText([]byte(rawHex)) != nil {
		return ""
	}
	tx := new(types.Transaction)
	if tx.UnmarshalBinary(data) != nil {
		return ""
	}
	return tx.Hash().Hex()
}
