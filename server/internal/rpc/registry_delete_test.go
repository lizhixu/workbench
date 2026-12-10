package rpc

import (
	"context"
	"io"
	"testing"
	"time"

	"watchman/proto/agentpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDeleteAgentUnbindsHubAndTokens(t *testing.T) {
	r := NewRegistry(t.TempDir(), nil)
	tok := r.IssueEnrollToken()
	hub, resp, err := r.Register(context.Background(), &agentpb.RegisterRequest{
		EnrollToken: tok,
		Hostname:    "host-del",
	}, "")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	hub.MockConnectForTest()
	if hub.IsClosed() {
		t.Fatal("expected connected hub to report IsClosed() == false")
	}

	if err := r.DeleteAgent(resp.GetAgentId()); err != nil {
		t.Fatalf("DeleteAgent: %v", err)
	}

	select {
	case <-hub.Done():
	case <-time.After(time.Second):
		t.Fatal("DeleteAgent did not close hub.Done()")
	}
	if !hub.IsClosed() {
		t.Error("expected hub.IsClosed() == true after DeleteAgent")
	}
	if r.GetAgent(resp.GetAgentId()) != nil {
		t.Error("expected agent to be removed from registry")
	}
	if r.Hub(resp.GetAgentId()) != nil {
		t.Error("expected hub to be removed from registry")
	}
	if _, _, err := r.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: resp.GetAgentId(),
	}, "Bearer "+resp.GetAuthToken()); err == nil {
		t.Error("expected deleted agent's auth token to be rejected")
	}

	fake := &fakeConnectServer{sent: make(chan *agentpb.ServerMessage, 1)}
	if hub.bind(fake) {
		t.Error("bind must refuse a closed hub")
	}
	if hub.stream != nil {
		t.Error("closed hub must not record a new stream")
	}
}

type deleteOnRegisterStream struct {
	grpc.ServerStream
	registry *Registry
	token    string
	first    bool
	agentID  string
}

func (s *deleteOnRegisterStream) Recv() (*agentpb.AgentMessage, error) {
	if s.first {
		return nil, io.EOF
	}
	s.first = true
	return &agentpb.AgentMessage{
		Payload: &agentpb.AgentMessage_Register{
			Register: &agentpb.RegisterRequest{
				EnrollToken: s.token,
				Hostname:    "deleted-during-connect",
			},
		},
	}, nil
}

func (s *deleteOnRegisterStream) Send(msg *agentpb.ServerMessage) error {
	if reg := msg.GetRegister(); reg != nil {
		s.agentID = reg.GetAgentId()
		_ = s.registry.DeleteAgent(s.agentID)
	}
	return nil
}

func (s *deleteOnRegisterStream) Context() context.Context { return context.Background() }

func TestConnectRejectsHubDeletedBeforeBind(t *testing.T) {
	r := NewRegistry(t.TempDir(), nil)
	stream := &deleteOnRegisterStream{
		registry: r,
		token:    r.IssueEnrollToken(),
	}
	err := NewServer(r, nil).Connect(stream)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("Connect error = %v, want codes.Aborted", err)
	}
	if status.Convert(err).Message() != "agent deleted" {
		t.Fatalf("Connect message = %q, want %q", status.Convert(err).Message(), "agent deleted")
	}
	if stream.agentID == "" || r.GetAgent(stream.agentID) != nil {
		t.Fatalf("agent should have been deleted during connect")
	}
}
