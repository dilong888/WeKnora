package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
)

type uploadFiles struct {
	interfaces.FileService
	saved, deleted bool
}

func (f *uploadFiles) SaveBytes(ctx context.Context, _ []byte, _ uint64, _ string, _ bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.saved = true
	return "resource://upload-test", nil
}
func (f *uploadFiles) DeleteFile(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.deleted = true
	return nil
}

type uploadRepo struct {
	interfaces.TemporaryDocumentRepository
	row            *types.TemporaryDocument
	cancel         context.CancelFunc
	fail, noCommit bool
	cleanupErr     error
	t              *testing.T
}

func (r *uploadRepo) Create(ctx context.Context, d *types.TemporaryDocument) error {
	if !r.noCommit {
		r.row = d
	}
	if r.cancel != nil {
		r.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 31*time.Second {
		r.t.Error("handoff must remain bounded")
	}
	if ctx.Value(uploadScopeKey{}) != "scope" {
		r.t.Error("request scope lost")
	}
	if r.fail {
		return errors.New("database response lost")
	}
	return nil
}
func (r *uploadRepo) DeleteScoped(ctx context.Context, _ uint64, _ string, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.row = nil
	return nil
}

func (r *uploadRepo) GetByID(ctx context.Context, _ uint64, _ string) (*types.TemporaryDocument, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.row, r.cleanupErr
}
func (r *uploadRepo) MarkFailed(ctx context.Context, _ uint64, _ string, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.row.Status = types.TemporaryDocumentStatusFailed
	r.row.ErrorMessage = message
	return nil
}

type uploadQueue struct {
	called bool
	fail   bool
}

func (q *uploadQueue) Enqueue(_ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	q.called = true
	if q.fail {
		return nil, errors.New("queue unavailable")
	}
	return &asynq.TaskInfo{}, nil
}

type uploadCatalog struct {
	interfaces.ResourceCatalog
	fail   bool
	cancel context.CancelFunc
}

func (c *uploadCatalog) Bind(ctx context.Context, _ string, _ string, _ string, _ string) error {
	if c.cancel != nil {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.fail {
		return errors.New("binding unavailable")
	}
	return nil
}

type uploadScopeKey struct{}
type brokenUploadReader struct{}

func (brokenUploadReader) Read([]byte) (int, error) { return 0, errors.New("upload interrupted") }

func TestUploadHandoffCancellationAndFailure(t *testing.T) {
	for _, name := range []string{"normal", "cancel_during_create", "cancel_during_bind", "create_committed_error", "create_not_committed_error", "bind_failure", "queue_failure", "recovery_failure", "canceled_before_storage", "broken_body"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), uploadScopeKey{}, "scope"))
			defer cancel()
			files := &uploadFiles{}
			repo := &uploadRepo{t: t}
			queue := &uploadQueue{}
			catalog := &uploadCatalog{}
			var reader io.Reader = strings.NewReader("test")
			switch name {
			case "cancel_during_create":
				repo.cancel = cancel
			case "cancel_during_bind":
				catalog.cancel = cancel
			case "create_committed_error":
				repo.fail = true
			case "create_not_committed_error":
				repo.fail = true
				repo.noCommit = true
			case "bind_failure":
				catalog.fail = true
			case "queue_failure":
				queue.fail = true
			case "recovery_failure":
				repo.fail = true
				repo.cleanupErr = errors.New("database offline")
			case "canceled_before_storage":
				cancel()
			case "broken_body":
				reader = brokenUploadReader{}
			}
			svc := &temporaryDocumentService{fileService: files, repo: repo, taskEnqueuer: queue, resourceCatalog: catalog}
			doc, err := svc.Create(ctx, 10000, "holdout-upload-session", "holdout.pdf", "application/pdf", 4, reader, types.TemporaryDocumentCreateOptions{})
			success := name == "normal" || name == "cancel_during_create" || name == "cancel_during_bind"
			if success {
				if err != nil || doc == nil || !queue.called || files.deleted {
					t.Fatalf("complete file must finish handoff: doc=%v err=%v queued=%v", doc, err, queue.called)
				}
				return
			}
			if err == nil {
				t.Fatal("failure must be returned")
			}
			if name == "canceled_before_storage" || name == "broken_body" {
				if files.saved || queue.called {
					t.Fatal("canceled/incomplete body must not be accepted")
				}
				return
			}
			if name == "recovery_failure" {
				if !strings.Contains(err.Error(), "recovery failed") || files.deleted {
					t.Fatal("unknown DB outcome must retain source and surface recovery error")
				}
				return
			}
			if repo.row != nil {
				if repo.row.Status != types.TemporaryDocumentStatusFailed || repo.row.ErrorMessage == "" || files.deleted {
					t.Fatalf("persisted row must become failed, retain source: %+v deleted=%v", repo.row, files.deleted)
				}
			} else if !files.deleted {
				t.Fatal("unreferenced file must be cleaned")
			}
			if name != "queue_failure" && queue.called {
				t.Fatal("invalid handoff must not enqueue")
			}
		})
	}
}
