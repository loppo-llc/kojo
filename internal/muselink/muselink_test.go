package muselink

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	testNodeID       = "homelink-a1b2c3"
	testSDKToken     = "mgst_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA0"
	testRefreshToken = "hatch_refresh:initial-refresh-tok"
	testSessionID    = "11111111-2222-3333-4444-555555555555"
)

// responderHandshake implements the Noise_XX_25519_AESGCM_SHA256 responder side
// so tests can run an end-to-end encrypted Muse Link server over WebSocket.
func responderHandshake(ctx context.Context, conn *websocket.Conn) (*CipherStream, *CipherStream, error) {
	typ, msg1, err := conn.Read(ctx)
	if err != nil {
		return nil, nil, err
	}
	if typ != websocket.MessageBinary || len(msg1) != 32 {
		return nil, nil, errors.New("bad msg1")
	}
	remoteEph, err := ecdh.X25519().NewPublicKey(msg1)
	if err != nil {
		return nil, nil, err
	}
	var protocol [32]byte
	copy(protocol[:], noiseProtocolName)
	ck := protocol[:]
	transcript := sha256Concat(protocol[:])
	transcript = sha256Concat(transcript, msg1)
	transcript = sha256Concat(transcript)

	localEph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	localStatic, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	ephPub := localEph.PublicKey().Bytes()
	transcript = sha256Concat(transcript, ephPub)

	eeShared, err := localEph.ECDH(remoteEph)
	if err != nil {
		return nil, nil, err
	}
	ck, eeKey := noiseHKDF2(ck, eeShared)
	encStatic, err := noiseEncrypt(eeKey, 0, localStatic.PublicKey().Bytes(), transcript)
	if err != nil {
		return nil, nil, err
	}
	transcript = sha256Concat(transcript, encStatic)

	esShared, err := localStatic.ECDH(remoteEph)
	if err != nil {
		return nil, nil, err
	}
	ck, esKey := noiseHKDF2(ck, esShared)
	encPayload, err := noiseEncrypt(esKey, 0, nil, transcript)
	if err != nil {
		return nil, nil, err
	}
	transcript = sha256Concat(transcript, encPayload)

	msg2 := make([]byte, 0, len(ephPub)+len(encStatic)+len(encPayload))
	msg2 = append(msg2, ephPub...)
	msg2 = append(msg2, encStatic...)
	msg2 = append(msg2, encPayload...)
	if err := conn.Write(ctx, websocket.MessageBinary, msg2); err != nil {
		return nil, nil, err
	}

	typ, msg3, err := conn.Read(ctx)
	if err != nil {
		return nil, nil, err
	}
	if typ != websocket.MessageBinary || len(msg3) < 64 {
		return nil, nil, errors.New("bad msg3")
	}
	encRemoteStatic := msg3[:48]
	remoteStaticBytes, err := noiseDecrypt(esKey, 1, encRemoteStatic, transcript)
	if err != nil {
		return nil, nil, err
	}
	remoteStatic, err := ecdh.X25519().NewPublicKey(remoteStaticBytes)
	if err != nil {
		return nil, nil, err
	}
	transcript = sha256Concat(transcript, encRemoteStatic)

	seShared, err := localEph.ECDH(remoteStatic)
	if err != nil {
		return nil, nil, err
	}
	ck, seKey := noiseHKDF2(ck, seShared)
	if _, err := noiseDecrypt(seKey, 0, msg3[48:], transcript); err != nil {
		return nil, nil, err
	}

	// Responder's inbound is initiator's outbound, and vice versa.
	inKey, outKey := noiseHKDF2(ck, nil)
	inStream, err := newCipherStream(inKey)
	if err != nil {
		return nil, nil, err
	}
	outStream, err := newCipherStream(outKey)
	if err != nil {
		return nil, nil, err
	}
	return outStream, inStream, nil
}

func serverResponseEnvelope(stream uint64, status int, body []byte, ended bool) []byte {
	var resp []byte
	resp = appendUint64Field(resp, 1, uint64(status))
	if len(body) > 0 {
		resp = appendBytesField(resp, 3, body)
	}
	if ended {
		resp = appendBoolField(resp, 4, true)
	}
	var frame []byte
	frame = appendUint64Field(frame, 1, stream)
	frame = appendBytesField(frame, 3, resp)
	return appendBytesField(nil, 1, frame)
}

func serverChunkEnvelope(stream uint64, body []byte, ended bool) []byte {
	var chunk []byte
	chunk = appendBytesField(chunk, 1, body)
	if ended {
		chunk = appendBoolField(chunk, 2, true)
	}
	var frame []byte
	frame = appendUint64Field(frame, 1, stream)
	frame = appendBytesField(frame, 4, chunk)
	return appendBytesField(nil, 1, frame)
}

// decodeClientEnvelope extracts stream id, kind (2=req, 4=body, 5=cancel),
// path (for req), and body bytes from a client->server envelope.
func decodeClientEnvelope(env []byte) (stream uint64, kind int, path string, body []byte, ended bool, err error) {
	outer, err := parseProtoFields(env)
	if err != nil {
		return 0, 0, "", nil, false, err
	}
	frameBytes, err := fieldBytes(outer, 2)
	if err != nil {
		return 0, 0, "", nil, false, err
	}
	frame, err := parseProtoFields(frameBytes)
	if err != nil {
		return 0, 0, "", nil, false, err
	}
	stream, err = fieldUint64(frame, 1, 0)
	if err != nil {
		return 0, 0, "", nil, false, err
	}
	if _, ok := frame[2]; ok {
		reqBytes, _ := fieldBytes(frame, 2)
		req, err := parseProtoFields(reqBytes)
		if err != nil {
			return 0, 0, "", nil, false, err
		}
		p, _ := fieldBytes(req, 2)
		b, _ := fieldBytes(req, 4)
		e, _ := fieldUint64(req, 5, 0)
		return stream, 2, string(p), b, e != 0, nil
	}
	if _, ok := frame[4]; ok {
		bBytes, _ := fieldBytes(frame, 4)
		bf, err := parseProtoFields(bBytes)
		if err != nil {
			return 0, 0, "", nil, false, err
		}
		b, _ := fieldBytes(bf, 1)
		e, _ := fieldUint64(bf, 2, 0)
		return stream, 4, "", b, e != 0, nil
	}
	if _, ok := frame[5]; ok {
		return stream, 5, "", nil, true, nil
	}
	return stream, 0, "", nil, false, errors.New("unknown client frame")
}

func TestNoiseAndWireFragmentRoundTrip(t *testing.T) {
	// Test large multi-fragment assembly (> 65489 bytes)
	bigBody := []byte(strings.Repeat("hello-muse-link-", 6000)) // 96 KB
	env := serverResponseEnvelope(3, 200, bigBody, true)
	frags := Fragments(env)
	if len(frags) < 2 {
		t.Fatalf("expected >= 2 fragments, got %d", len(frags))
	}
	asm := NewResponseAssembler()
	var frame *ResponseFrame
	for i, f := range frags {
		got, err := asm.Push(f)
		if err != nil {
			t.Fatalf("frag %d: %v", i, err)
		}
		if i < len(frags)-1 && got != nil {
			t.Fatalf("assembled prematurely at frag %d", i)
		}
		frame = got
	}
	if frame == nil || frame.Stream != 3 || !frame.HasStatus || frame.Status != 200 || !frame.Ended || string(frame.Body) != string(bigBody) {
		t.Fatalf("bad assembled frame: stream=%d status=%d ended=%v len=%d", frame.Stream, frame.Status, frame.Ended, len(frame.Body))
	}
}

func TestEndToEndSendSideChatAndTokenRefresh(t *testing.T) {
	var mu sync.Mutex
	var gotMessage string
	var gotSession string
	var gotDevice string
	var gotVMID string
	var gotVMToken string
	lookupStatus := http.StatusOK
	unpair := false

	// Mock Muse Link Noise WS server
	noiseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotVMID = r.URL.Query().Get("vm_id")
		gotVMToken = r.Header.Get("Authorization")
		lStatus := lookupStatus
		doUnpair := unpair
		mu.Unlock()

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		outStream, inStream, err := responderHandshake(ctx, conn)
		if err != nil {
			t.Errorf("responder handshake: %v", err)
			return
		}

		sendEnv := func(env []byte) error {
			for _, f := range Fragments(env) {
				ct, err := outStream.Encrypt(f)
				if err != nil {
					return err
				}
				if err := conn.Write(ctx, websocket.MessageBinary, ct); err != nil {
					return err
				}
			}
			return nil
		}

		readEnv := func() ([]byte, error) {
			for {
				_, ct, err := conn.Read(ctx)
				if err != nil {
					return nil, err
				}
				pt, err := inStream.Decrypt(ct)
				if err != nil {
					return nil, err
				}
				frag, err := parseProtoFields(pt)
				if err != nil {
					return nil, err
				}
				part, _ := fieldBytes(frag, 4)
				return part, nil
			}
		}

		var ctrl ControlParser
		for {
			env, err := readEnv()
			if err != nil {
				return
			}
			stream, kind, path, body, _, err := decodeClientEnvelope(env)
			if err != nil {
				t.Errorf("decode client env: %v", err)
				return
			}
			switch stream {
			case controlStreamID:
				if kind == 2 && path == "/link-control" {
					_ = sendEnv(serverResponseEnvelope(controlStreamID, 200, nil, false))
				} else if kind == 4 {
					msgs, err := ctrl.Push(body)
					if err != nil {
						t.Errorf("ctrl push: %v", err)
						return
					}
					for _, m := range msgs {
						if doUnpair {
							ev, _ := ControlMessage(map[string]any{"event": "link.unpaired"})
							_ = sendEnv(serverChunkEnvelope(controlStreamID, ev, false))
							continue
						}
						ack, _ := ControlMessage(map[string]any{"type": "res", "id": m["id"], "ok": true})
						_ = sendEnv(serverChunkEnvelope(controlStreamID, ack, false))
					}
				}
			case lookupStreamID:
				if kind == 2 && path == "/chat/subscribe" {
					_ = sendEnv(serverResponseEnvelope(lookupStreamID, lStatus, nil, lStatus != http.StatusOK))
				}
			case postStreamID:
				if kind == 2 && path == "/chat/stream" {
					var req map[string]any
					if err := json.Unmarshal(body, &req); err != nil {
						t.Errorf("decode chat/stream: %v", err)
						return
					}
					mu.Lock()
					gotMessage, _ = req["message"].(string)
					gotSession, _ = req["session_id"].(string)
					gotDevice, _ = req["device_id"].(string)
					mu.Unlock()
					_ = sendEnv(serverResponseEnvelope(postStreamID, 200, []byte(`{"ok":true,"request_id":"r1"}`), true))
					return
				}
			}
		}
	}))
	defer noiseSrv.Close()

	// Mock api.muse.ai server
	refreshCount := 0
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device_token/refresh":
			refreshCount++
			if r.Header.Get("Authorization") != "Bearer "+testRefreshToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payload": map[string]any{
					"access_token":  "fresh-access-tok",
					"refresh_token": "hatch_refresh:rotated-refresh-tok",
				},
			})
		case "/fetch_vms":
			if r.Header.Get("Authorization") != "Bearer fresh-access-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vm_list": []map[string]any{
					{"vm_id": "vm-secondary", "vm_auth_token": "tok-sec", "vm_ws_url": "wss://x", "default": false},
					{"vm_id": "vm-primary", "vm_auth_token": "tok-prim", "vm_ws_url": "wss://x", "default": true},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	client := NewClient()
	client.APIBase = apiSrv.URL
	client.NoiseURL = "ws" + strings.TrimPrefix(noiseSrv.URL, "http") + "/v1/noise"

	// 1) Stale cached access token -> 401 -> rotates refresh token -> delivers to default VM.
	dev := Device{
		NodeID:        testNodeID,
		SDKToken:      testSDKToken,
		RefreshToken:  testRefreshToken,
		AccessToken:   "expired-access-tok",
		AccessSavedAt: time.Now().UnixMilli(),
	}
	var persisted Device
	err := client.Send(context.Background(), dev, "", testSessionID, "[kojo] hello Meta!", func(next Device) error {
		persisted = next
		return nil
	})
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if refreshCount != 1 {
		t.Fatalf("refreshCount = %d, want 1", refreshCount)
	}
	if persisted.RefreshToken != "hatch_refresh:rotated-refresh-tok" || persisted.AccessToken != "fresh-access-tok" {
		t.Fatalf("persisted rotated device = %+v", persisted)
	}
	mu.Lock()
	if gotVMID != "vm-primary" || gotVMToken != "Bearer tok-prim" || gotMessage != "[kojo] hello Meta!" || gotSession != testSessionID || gotDevice != testNodeID {
		t.Fatalf("unexpected delivery: vm=%q tok=%q msg=%q sess=%q dev=%q", gotVMID, gotVMToken, gotMessage, gotSession, gotDevice)
	}
	mu.Unlock()

	// 2) Missing side chat -> ErrSideChatNotFound
	mu.Lock()
	lookupStatus = http.StatusNotFound
	mu.Unlock()
	err = client.Send(context.Background(), persisted, "", testSessionID, "hi", nil)
	if !errors.Is(err, ErrSideChatNotFound) {
		t.Fatalf("expected ErrSideChatNotFound, got %v", err)
	}

	// 3) Unpaired device -> ErrDeviceUnpaired
	mu.Lock()
	lookupStatus = http.StatusOK
	unpair = true
	mu.Unlock()
	err = client.Send(context.Background(), persisted, "", testSessionID, "hi", nil)
	if !errors.Is(err, ErrDeviceUnpaired) {
		t.Fatalf("expected ErrDeviceUnpaired, got %v", err)
	}
}
