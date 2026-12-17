package muselink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

const (
	controlStreamID = 1
	lookupStreamID  = 2
	postStreamID    = 3

	sendLinkTimeout   = 60 * time.Second
	lookupLinkTimeout = 15 * time.Second
	maxChatRespBytes  = 1 << 20
	streamBodyChunk   = 16 << 10
	inlineBodyLimit   = 64 << 10
)

type noiseChannel struct {
	conn *websocket.Conn
	out  *CipherStream
	in   *CipherStream
	asm  *ResponseAssembler
}

func (c *Client) dialNoise(ctx context.Context, lease VMLease) (*noiseChannel, error) {
	var endpoint string
	if c.NoiseURL != "" {
		u, err := url.Parse(c.NoiseURL)
		if err != nil {
			return nil, fmt.Errorf("muselink: invalid noise url: %w", err)
		}
		q := u.Query()
		q.Set("vm_id", lease.VMID)
		u.RawQuery = q.Encode()
		endpoint = u.String()
	} else {
		u := &url.URL{
			Scheme: "wss",
			Host:   lease.NoiseHost,
			Path:   "/v1/noise",
		}
		q := u.Query()
		q.Set("vm_id", lease.VMID)
		u.RawQuery = q.Encode()
		endpoint = u.String()
	}

	opts := &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + lease.VMToken},
		},
		HTTPClient: c.httpClient(),
	}
	conn, _, err := websocket.Dial(ctx, endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("muselink: websocket dial: %w", err)
	}
	conn.SetReadLimit(noiseMaxMsgLen)

	hs, err := StartHandshake()
	if err != nil {
		conn.CloseNow()
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, hs.Message1()); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("muselink: send noise msg1: %w", err)
	}
	typ, msg2, err := conn.Read(ctx)
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("muselink: read noise msg2: %w", err)
	}
	if typ != websocket.MessageBinary {
		conn.CloseNow()
		return nil, errors.New("muselink: expected binary noise msg2")
	}
	res, err := hs.Finish(msg2)
	if err != nil {
		conn.CloseNow()
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, res.Message3); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("muselink: send noise msg3: %w", err)
	}
	return &noiseChannel{
		conn: conn,
		out:  res.Outbound,
		in:   res.Inbound,
		asm:  NewResponseAssembler(),
	}, nil
}

func (ch *noiseChannel) close() {
	_ = ch.conn.Close(websocket.StatusNormalClosure, "")
}

func (ch *noiseChannel) writeEnvelope(ctx context.Context, env []byte) error {
	for _, frag := range Fragments(env) {
		ct, err := ch.out.Encrypt(frag)
		if err != nil {
			return err
		}
		if err := ch.conn.Write(ctx, websocket.MessageBinary, ct); err != nil {
			return err
		}
	}
	return nil
}

func (ch *noiseChannel) readFrame(ctx context.Context) (*ResponseFrame, error) {
	for {
		typ, ct, err := ch.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ != websocket.MessageBinary || len(ct) < noiseTagSize {
			return nil, errors.New("muselink: invalid noise packet")
		}
		pt, err := ch.in.Decrypt(ct)
		if err != nil {
			return nil, err
		}
		frame, err := ch.asm.Push(pt)
		if err != nil {
			return nil, err
		}
		if frame != nil {
			return frame, nil
		}
	}
}

func subscribeRequest(stream uint64, sessionID string) []byte {
	body, _ := json.Marshal(map[string]string{"session_id": sessionID})
	return RequestEnvelope(
		stream,
		"/chat/subscribe",
		[][2]string{
			{"Content-Type", "application/json"},
			{"Accept", "application/x-ndjson"},
			{"x-request-id", uuid.NewString()},
			{"x-app-id", "musegadget"},
		},
		body,
	)
}

func chatStatusExists(frame *ResponseFrame) (bool, error) {
	if !frame.HasStatus {
		return false, errors.New("muselink: side chat lookup missing status")
	}
	if frame.Status == http.StatusNotFound {
		return false, nil
	}
	if frame.Status >= 200 && frame.Status < 300 {
		return true, nil
	}
	return false, fmt.Errorf("muselink: side chat lookup HTTP %d", frame.Status)
}

// SendSideChat delivers message into an existing Muse side chat over Noise Link.
func (c *Client) SendSideChat(ctx context.Context, lease VMLease, nodeID, sessionID, message string) error {
	if !ValidateNodeID(nodeID) || !ValidateSessionID(sessionID) {
		return errors.New("muselink: invalid nodeId or sessionId")
	}
	ctx, cancel := context.WithTimeout(ctx, sendLinkTimeout)
	defer cancel()

	ch, err := c.dialNoise(ctx, lease)
	if err != nil {
		return err
	}
	defer ch.close()

	regID := uuid.NewString()
	if err := ch.writeEnvelope(ctx, RequestEnvelope(controlStreamID, "/link-control", nil, nil)); err != nil {
		return fmt.Errorf("muselink: open control stream: %w", err)
	}
	regMsg, err := ControlMessage(map[string]any{
		"type":   "req",
		"id":     regID,
		"method": "link.register",
		"params": map[string]any{
			"node_id":             nodeID,
			"display_name":        "kojo",
			"platform":            "linux",
			"version":             "0.1.0",
			"device_family":       "gadget",
			"model_id":            "kojo",
			"metadata":            map[string]any{"model_name": "kojo"},
			"is_wakeup_supported": false,
			"commands_v2":         map[string]any{},
		},
	})
	if err != nil {
		return err
	}
	if err := ch.writeEnvelope(ctx, BodyEnvelope(controlStreamID, regMsg, false)); err != nil {
		return fmt.Errorf("muselink: send link.register: %w", err)
	}

	var ctrl ControlParser
	var awaiting uint64 = controlStreamID
	var chatStatus int
	hasChatStatus := false
	var ackBuf strings.Builder

	for {
		frame, err := ch.readFrame(ctx)
		if err != nil {
			return err
		}
		if frame.Stream != controlStreamID && frame.Stream != awaiting {
			continue
		}
		if frame.Reset {
			return errors.New("muselink: Muse reset an active Link stream")
		}

		switch frame.Stream {
		case controlStreamID:
			if frame.Ended || (frame.HasStatus && (frame.Status < 200 || frame.Status >= 300)) {
				return errors.New("muselink: Muse closed the control stream")
			}
			replies, err := ctrl.Push(frame.Body)
			if err != nil {
				return err
			}
			for _, reply := range replies {
				if ev, _ := reply["event"].(string); ev == "link.unpaired" || ev == "node.unpaired" {
					return ErrDeviceUnpaired
				}
				if awaiting != controlStreamID || reply["id"] != regID || reply["method"] != nil {
					continue
				}
				if reply["error"] != nil {
					return fmt.Errorf("muselink: gadget registration rejected: %v", reply["error"])
				}
				if okVal, hasOK := reply["ok"].(bool); hasOK && !okVal {
					return errors.New("muselink: gadget registration rejected")
				}
				awaiting = lookupStreamID
				if err := ch.writeEnvelope(ctx, subscribeRequest(lookupStreamID, sessionID)); err != nil {
					return fmt.Errorf("muselink: subscribe lookup: %w", err)
				}
			}

		case lookupStreamID:
			exists, err := chatStatusExists(frame)
			if err != nil {
				return err
			}
			if !exists {
				return ErrSideChatNotFound
			}
			if !frame.Ended {
				if err := ch.writeEnvelope(ctx, CancelEnvelope(lookupStreamID)); err != nil {
					return err
				}
			}
			awaiting = postStreamID
			headers := [][2]string{
				{"Content-Type", "application/json"},
				{"x-request-id", uuid.NewString()},
				{"x-app-id", "musegadget"},
			}
			body, err := json.Marshal(map[string]any{
				"message":         message,
				"output_modality": "text",
				"device_id":       nodeID,
				"session_id":      sessionID,
			})
			if err != nil {
				return err
			}
			if len(body) <= inlineBodyLimit {
				if err := ch.writeEnvelope(ctx, RequestEnvelope(postStreamID, "/chat/stream", headers, body)); err != nil {
					return fmt.Errorf("muselink: send chat/stream: %w", err)
				}
			} else {
				if err := ch.writeEnvelope(ctx, RequestEnvelope(postStreamID, "/chat/stream", headers, nil)); err != nil {
					return fmt.Errorf("muselink: open chat/stream: %w", err)
				}
				for start := 0; start < len(body); start += streamBodyChunk {
					end := start + streamBodyChunk
					if end > len(body) {
						end = len(body)
					}
					if err := ch.writeEnvelope(ctx, BodyEnvelope(postStreamID, body[start:end], end == len(body))); err != nil {
						return fmt.Errorf("muselink: send chat/stream chunk: %w", err)
					}
				}
			}

		case postStreamID:
			if frame.HasStatus {
				if hasChatStatus || frame.Status < 100 || frame.Status > 599 {
					return errors.New("muselink: invalid chat response status")
				}
				if frame.Status == http.StatusTooManyRequests {
					return ErrRateLimited
				}
				chatStatus = frame.Status
				hasChatStatus = true
			}
			if !hasChatStatus || ackBuf.Len()+len(frame.Body) > maxChatRespBytes {
				return errors.New("muselink: invalid chat response body")
			}
			ackBuf.Write(frame.Body)
			if frame.Ended {
				if chatStatus < 200 || chatStatus >= 300 {
					return fmt.Errorf("muselink: chat/stream returned HTTP %d", chatStatus)
				}
				raw := ackBuf.String()
				if !utf8.ValidString(raw) {
					return errors.New("muselink: invalid utf-8 chat/stream response")
				}
				var obj map[string]any
				if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
					return errors.New("muselink: chat/stream response is not a JSON object")
				}
				return nil
			}
		}
	}
}

// SideChatExists checks whether sessionID exists on the leased VM.
func (c *Client) SideChatExists(ctx context.Context, lease VMLease, sessionID string) (bool, error) {
	if !ValidateSessionID(sessionID) {
		return false, errors.New("muselink: invalid sessionId")
	}
	ctx, cancel := context.WithTimeout(ctx, lookupLinkTimeout)
	defer cancel()

	ch, err := c.dialNoise(ctx, lease)
	if err != nil {
		return false, err
	}
	defer ch.close()

	if err := ch.writeEnvelope(ctx, subscribeRequest(1, sessionID)); err != nil {
		return false, err
	}
	frame, err := ch.readFrame(ctx)
	if err != nil {
		return false, err
	}
	if frame.Stream != 1 || frame.Reset {
		return false, errors.New("muselink: invalid side chat lookup response")
	}
	return chatStatusExists(frame)
}

// Send resolves leased VMs (rotating tokens as needed) and delivers message
// to sessionID. Returns the HTTP-like status (200 on success) or error.
func (c *Client) Send(ctx context.Context, dev Device, vmID, sessionID, message string, onRotated func(Device) error) error {
	leases, _, err := c.FetchVMs(ctx, dev, vmID, onRotated)
	if err != nil {
		return err
	}
	var lastErr error
	for _, lease := range leases {
		err := c.SendSideChat(ctx, lease, dev.NodeID, sessionID, message)
		if err == nil {
			return nil
		}
		lastErr = err
		// Don't try another VM when the chat itself doesn't exist or device is unpaired.
		if errors.Is(err, ErrSideChatNotFound) || errors.Is(err, ErrDeviceUnpaired) || errors.Is(err, ErrRateLimited) {
			return err
		}
	}
	return lastErr
}
