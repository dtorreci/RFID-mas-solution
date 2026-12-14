package main

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestBuildMessagePong_MatchesNodeDest(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 500000000, time.UTC)
	pingTime := now.Add(-42 * time.Millisecond)

	agent := &Agent{
		nodeID:    CanonicalNodeID,
		startTime: now.Add(-120 * time.Second),
	}

	pingEnv := BinduEnvelope{
		Type:     "MessagePing",
		Group:    "system",
		Producer: "root",
		ID:       "ping-12345",
		Src:      "root",
		NodeDest: CanonicalNodeID,
		PingWhen: pingTime.Format(time.RFC3339Nano),
		When:     pingTime.Format(time.RFC3339Nano),
	}
	pingFields := map[string]any{
		"trace": []any{"root"},
	}

	pong, ok := agent.buildMessagePong(pingEnv, pingFields, now)
	if !ok {
		t.Fatalf("expected buildMessagePong to accept ping for %s", CanonicalNodeID)
	}
	if pong.Type != "MessagePong" {
		t.Errorf("expected $type=MessagePong, got %q", pong.Type)
	}
	if pong.Version != "1.0.3" {
		t.Errorf("expected $version=1.0.3, got %q", pong.Version)
	}
	if pong.ID != "ping-12345" {
		t.Errorf("expected $id=ping-12345, got %q", pong.ID)
	}
	if pong.NodeDest != "root" {
		t.Errorf("expected $node-dest=root, got %q", pong.NodeDest)
	}
	if pong.Src != CanonicalNodeID || pong.Producer != CanonicalNodeID {
		t.Errorf("expected $src and $producer=%s, got src=%q producer=%q", CanonicalNodeID, pong.Src, pong.Producer)
	}
	if pong.CausationID != "ping-12345" || pong.CorrelationID != "ping-12345" {
		t.Errorf("expected correlation/causation=ping-12345, got corr=%q caus=%q", pong.CorrelationID, pong.CausationID)
	}

	fields, ok := pong.Fields.(map[string]any)
	if !ok {
		t.Fatalf("expected Fields to be map[string]any")
	}
	rtt, ok := fields["rtt_ms"].(float64)
	if !ok || rtt < 41.0 || rtt > 43.0 {
		t.Errorf("expected rtt_ms ~42.0, got %v", fields["rtt_ms"])
	}
	trace, ok := fields["trace"].([]string)
	if !ok || len(trace) != 2 || trace[0] != "root" || trace[1] != CanonicalNodeID {
		t.Errorf("expected trace=[root %s], got %v", CanonicalNodeID, fields["trace"])
	}
}

func TestBuildMessagePong_IgnoresOtherNodeOrSelfHeartbeat(t *testing.T) {
	now := time.Now().UTC()
	agent := &Agent{nodeID: CanonicalNodeID}

	// Other node destination
	if _, ok := agent.buildMessagePong(BinduEnvelope{
		Type:     "MessagePing",
		Producer: "root",
		NodeDest: "other-node",
	}, nil, now); ok {
		t.Errorf("expected ping for other-node to be ignored")
	}

	// Self heartbeat ping towards root
	if _, ok := agent.buildMessagePong(BinduEnvelope{
		Type:     "MessagePing",
		Producer: CanonicalNodeID,
		NodeDest: "root",
	}, nil, now); ok {
		t.Errorf("expected self heartbeat ping to root to be ignored")
	}
}

func TestBuildMessagePong_FallbackTargetNodeIDInFields(t *testing.T) {
	now := time.Now().UTC()
	agent := &Agent{nodeID: CanonicalNodeID}

	pong, ok := agent.buildMessagePong(BinduEnvelope{
		Type:     "MessagePing",
		Group:    "mesh",
		Producer: "console",
		ID:       "ping-fld-1",
	}, map[string]any{
		"target_node_id": CanonicalNodeID,
	}, now)
	if !ok {
		t.Fatalf("expected target_node_id fallback to match")
	}
	if pong.Group != "mesh" || pong.NodeDest != "root" {
		t.Errorf("unexpected group/dest: group=%q dest=%q", pong.Group, pong.NodeDest)
	}
}

func TestMQTTPublishAndHandleIncoming_MessagePingToPong(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	agent := &Agent{
		nodeID:    CanonicalNodeID,
		startTime: time.Now().Add(-10 * time.Second),
		mqttConn:  clientConn,
		running:   true,
	}

	pingPayload, err := json.Marshal(BinduEnvelope{
		Type:     "MessagePing",
		Group:    "system",
		Producer: "root",
		ID:       "ping-pipe-99",
		Src:      "root",
		NodeDest: CanonicalNodeID,
		When:     time.Now().UTC().Add(-15 * time.Millisecond).Format(time.RFC3339Nano),
		Fields:   map[string]any{},
	})
	if err != nil {
		t.Fatalf("marshal ping: %v", err)
	}

	var varHdr []byte
	varHdr = append(varHdr, encodeMqttString("MessagePing/system/root")...)
	pid := make([]byte, 2)
	binary.BigEndian.PutUint16(pid, 7)
	varHdr = append(varHdr, pid...)
	pubPkt := buildMQTTPacket(0x32, append(varHdr, pingPayload...)) // QoS 1

	stopChan := make(chan struct{})
	defer close(stopChan)

	errCh := make(chan error, 1)
	go func() {
		// 1. Send PUBLISH(MessagePing/system/root) to agent
		if _, err := serverConn.Write(pubPkt); err != nil {
			errCh <- err
			return
		}
		// 2. Expect PUBACK (0x40) + PUBLISH(bindu/in with MessagePong)
		seenPong := false
		for !seenPong {
			hdr, body, err := readMQTTPacket(serverConn)
			if err != nil {
				errCh <- err
				return
			}
			if hdr&0xF0 == 0x40 {
				continue // PUBACK
			}
			if hdr&0xF0 == 0x30 {
				topic, _, _, payload, perr := parseMQTTPublish(hdr, body)
				if perr != nil {
					errCh <- perr
					return
				}
				if topic != "bindu/in" {
					continue
				}
				var out BinduEnvelope
				if uerr := json.Unmarshal(payload, &out); uerr != nil {
					errCh <- uerr
					return
				}
				if out.Type == "MessagePong" && out.ID == "ping-pipe-99" && out.Version == "1.0.3" {
					seenPong = true
				}
			}
		}
		errCh <- nil
	}()

	go agent.mqttReadLoop(clientConn, stopChan)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("pipe test failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for MessagePong")
	}
}
