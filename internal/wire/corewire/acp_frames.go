package corewire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// AckRecvPayload acknowledges receipt through Seq on FrameAckRecv.
type AckRecvPayload struct {
	Seq uint64 `json:"seq"`
}

// ACPCheckpointPayload carries the same snapshot in FrameACPCheckpoint and
// FrameACPCheckpointData. The core can relay the ACP state as opaque JSON.
type ACPCheckpointPayload struct {
	Seq           uint64          `json:"seq"`
	ProtocolVer   string          `json:"protocol_version"` // "v1" | "v2"
	AgentSessID   string          `json:"agent_session_id"`
	InitRaw       json.RawMessage `json:"init_raw,omitempty"`
	ControlState  json.RawMessage `json:"control_state,omitempty"`
	OpenTurnState json.RawMessage `json:"open_turn_state,omitempty"`
}

// OrphanRPCResultPayload carries a late response to a previous controller's request.
type OrphanRPCResultPayload struct {
	Method string          `json:"method"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

const rpcSeqBytes = 8

// EncodeRPCSend returns a FrameRPCSend payload backed by line, stripping trailing CR/LF.
func EncodeRPCSend(line []byte) ([]byte, error) {
	return rpcLine(line, MaxFramePayload)
}

// DecodeRPCSend returns the single NDJSON record as a slice of payload.
func DecodeRPCSend(payload []byte) ([]byte, error) {
	if len(payload) > MaxFramePayload {
		return nil, errors.New("corewire: oversized RPC_SEND payload")
	}
	return rpcLine(payload, MaxFramePayload)
}

// EncodeRPCRecv prefixes the normalized NDJSON record with its big-endian sequence.
func EncodeRPCRecv(seq uint64, line []byte) ([]byte, error) {
	line, err := rpcLine(line, MaxFramePayload-rpcSeqBytes)
	if err != nil {
		return nil, err
	}
	return EncodeSeqDataPayload(seq, line), nil
}

// DecodeRPCRecv returns the sequence and a single NDJSON record backed by payload.
func DecodeRPCRecv(payload []byte) (uint64, []byte, error) {
	if len(payload) > MaxFramePayload {
		return 0, nil, errors.New("corewire: oversized RPC_RECV payload")
	}
	seq, line, err := DecodeSeqDataPayload(payload)
	if err != nil {
		return 0, nil, err
	}
	line, err = rpcLine(line, MaxFramePayload-rpcSeqBytes)
	if err != nil {
		return 0, nil, err
	}
	return seq, line, nil
}

func rpcLine(line []byte, limit int) ([]byte, error) {
	line = bytes.TrimRight(line, "\r\n")
	if len(line) > limit {
		return nil, fmt.Errorf("corewire: RPC line length %d exceeds %d bytes", len(line), limit)
	}
	object := bytes.TrimLeft(line, " \t")
	if len(object) == 0 || object[0] != '{' || bytes.ContainsAny(line, "\r\n") || !utf8.Valid(line) || !json.Valid(object) {
		return nil, errors.New("corewire: expected a single-line JSON object")
	}
	return line, nil
}
