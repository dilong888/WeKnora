package session

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type completeAttachments struct {
	interfaces.TemporaryDocumentService
	state    string
	getErr   error
	resolved []string
}

func (s *completeAttachments) Get(_ context.Context, _ uint64, _, id string) (*types.TemporaryDocument, error) {
	if id == "layout" {
		return &types.TemporaryDocument{ID: id, Status: types.TemporaryDocumentStatusReady}, nil
	}
	if s.getErr != nil || s.state == "missing" {
		return nil, s.getErr
	}
	return &types.TemporaryDocument{ID: id, FileName: "unseen-fixture.pdf", Status: s.state, ErrorMessage: "image fetch failed"}, nil
}

func (s *completeAttachments) ResolveForPrompt(_ context.Context, _ uint64, _ string, ids []string, _ string) (*types.TemporaryDocumentPromptResult, error) {
	s.resolved = append([]string{}, ids...)
	return &types.TemporaryDocumentPromptResult{}, nil
}

type attachmentFailureMessages struct {
	interfaces.MessageService
	updated *types.Message
}

func (s *attachmentFailureMessages) UpdateMessage(_ context.Context, m *types.Message) error {
	s.updated = m
	return nil
}

func TestStrictAttachmentFailureHasVisibleTerminal(t *testing.T) {
	for _, agent := range []string{"strict"} {
		for _, state := range []string{"ready", "failed", "missing", "unexpected", "read_error", "processing"} {
			t.Run(agent+"/"+state, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
				defer cancel()
				docs := &completeAttachments{state: state}
				if state == "read_error" {
					docs.getErr = errors.New("status storage unavailable")
				}
				messages := &attachmentFailureMessages{}
				h := &Handler{temporaryDocuments: docs, messageService: messages}
				rc := &qaRequestContext{sessionID: "test-session", session: &types.Session{TenantID: 7}, attachmentIDs: []string{"layout", "fixture"}}
				if agent != "ordinary" {
					rc.customAgent = &types.CustomAgent{}
					rc.customAgent.Config.AttachmentRequireAllReady = agent == "strict"
				}
				stream := &sseStreamContext{asyncCtx: ctx, eventBus: event.NewEventBus(), assistantMessage: &types.Message{ID: "answer"}}
				err := h.resolveTemporaryAttachments(stream, rc)
				if state == "ready" {
					if err != nil || !reflect.DeepEqual(docs.resolved, rc.attachmentIDs) {
						t.Fatalf("complete input changed: %v %v", err, docs.resolved)
					}
					return
				}
				if err == nil || len(docs.resolved) != 0 {
					t.Fatalf("incomplete attachments reached the model: error=%v resolved=%v", err, docs.resolved)
				}
				if state == "processing" {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("cancellation lost: %v", err)
					}
					return
				}
				if state == "failed" && !strings.Contains(err.Error(), "unseen-fixture.pdf") {
					t.Fatalf("failed file not named: %v", err)
				}
				if messages.updated == nil || !messages.updated.IsCompleted || !strings.Contains(messages.updated.Content, err.Error()) {
					t.Fatal("failure must remain visible after page reload")
				}
			})
		}
	}
}

func TestStrictWaitRemainsBounded(t *testing.T) {
	if strictAttachmentWaitTimeout != 10*time.Minute {
		t.Fatal("do not hide slow parsing behind a longer user wait")
	}
}

func TestStrictConfiguredTimeoutPersistsTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	docs := &completeAttachments{state: "processing"}
	messages := &attachmentFailureMessages{}
	h := &Handler{temporaryDocuments: docs, messageService: messages}
	rc := &qaRequestContext{sessionID: "test-session", session: &types.Session{TenantID: 7}, attachmentIDs: []string{"fixture"}, customAgent: &types.CustomAgent{}}
	rc.customAgent.Config.AttachmentRequireAllReady = true
	rc.customAgent.Config.AttachmentParseWaitTimeoutSec = 1
	stream := &sseStreamContext{asyncCtx: ctx, eventBus: event.NewEventBus(), assistantMessage: &types.Message{ID: "answer"}}
	err := h.resolveTemporaryAttachments(stream, rc)
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || len(docs.resolved) != 0 {
		t.Fatalf("configured wait must end before parent without starting analysis: %v", err)
	}
	if messages.updated == nil || !messages.updated.IsCompleted || messages.updated.Content != err.Error() || !strings.Contains(err.Error(), "unseen-fixture.pdf") {
		t.Fatal("configured timeout must persist the same named error sent to the stream")
	}
}
