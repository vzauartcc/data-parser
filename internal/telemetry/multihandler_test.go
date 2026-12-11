package telemetry

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestMultiHandler_Enabled(t *testing.T) {
	handlerOne := &mockHandler{enabled: true}
	handlerTwo := &mockHandler{enabled: false}

	mh := NewMultiHandler(handlerOne, handlerTwo)

	ctx := context.Background()
	if !mh.Enabled(ctx, slog.LevelInfo) {
		t.Error("MultiHandler.Enabled should return true if any handler is enabled")
	}
}

func TestMultiHandler_Handle(t *testing.T) {
	handlerOne := &mockHandler{enabled: true}
	handlerTwo := &mockHandler{enabled: true}

	mh := NewMultiHandler(handlerOne, handlerTwo)

	ctx := context.Background()
	r := slog.NewRecord(time.Now(), slog.LevelInfo, "test", 0)

	handleErr := mh.Handle(ctx, r)
	if handleErr != nil {
		t.Errorf("MultiHandler.Handle returned error: %v", handleErr)
	}

	if !handlerOne.handled {
		t.Error("first handler not called")
	}

	if !handlerTwo.handled {
		t.Error("second handler not called")
	}
}

func TestMultiHandler_HandleJoinsErrors(t *testing.T) {
	mh := NewMultiHandler(
		&mockHandler{enabled: true, err: errHandlerOne},
		&mockHandler{enabled: true, err: errHandlerTwo},
	)

	handleErr := mh.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "test", 0))
	if !errors.Is(handleErr, errHandlerOne) {
		t.Errorf("Handle() error = %v, want it to include %v", handleErr, errHandlerOne)
	}

	if !errors.Is(handleErr, errHandlerTwo) {
		t.Errorf("Handle() error = %v, want it to include %v", handleErr, errHandlerTwo)
	}
}

func TestMultiHandler_HandleSkipsDisabledHandlers(t *testing.T) {
	disabled := &mockHandler{enabled: false, err: errDisabledHandler}

	mh := NewMultiHandler(disabled)

	handleErr := mh.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "test", 0))
	if handleErr != nil {
		t.Errorf("Handle() error = %v, want nil", handleErr)
	}

	if disabled.handled {
		t.Error("disabled handler was called")
	}
}

func TestMultiHandler_WithAttrs(t *testing.T) {
	handlerOne := &mockHandler{enabled: true}
	handlerTwo := &mockHandler{enabled: true}

	mh := NewMultiHandler(handlerOne, handlerTwo)

	newHandler := mh.WithAttrs([]slog.Attr{{Key: "key", Value: slog.StringValue("value")}})

	if _, ok := newHandler.(*MultiHandler); !ok {
		t.Error("WithAttrs should return a MultiHandler")
	}
}

func TestMultiHandler_WithGroup(t *testing.T) {
	handlerOne := &mockHandler{enabled: true}
	handlerTwo := &mockHandler{enabled: true}

	mh := NewMultiHandler(handlerOne, handlerTwo)

	newHandler := mh.WithGroup("group")

	if _, ok := newHandler.(*MultiHandler); !ok {
		t.Error("WithGroup should return a MultiHandler")
	}
}

func TestMultiHandler_WithAttrsForwardsToChildren(t *testing.T) {
	var first, second bytes.Buffer

	handler := NewMultiHandler(
		slog.NewTextHandler(&first, nil),
		slog.NewTextHandler(&second, nil),
	)

	slog.New(handler).With("svc", "parser").Info("hello")

	for name, got := range map[string]string{"first": first.String(), "second": second.String()} {
		if !strings.Contains(got, "svc=parser") || !strings.Contains(got, "msg=hello") {
			t.Errorf("%s handler output %q missing forwarded attrs", name, got)
		}
	}
}

func TestMultiHandler_WithGroupForwardsToChildren(t *testing.T) {
	var first, second bytes.Buffer

	handler := NewMultiHandler(
		slog.NewTextHandler(&first, nil),
		slog.NewTextHandler(&second, nil),
	)

	slog.New(handler).WithGroup("run").Info("hello", "count", 2)

	for name, got := range map[string]string{"first": first.String(), "second": second.String()} {
		if !strings.Contains(got, "run.count=2") || !strings.Contains(got, "msg=hello") {
			t.Errorf("%s handler output %q missing forwarded group", name, got)
		}
	}
}

type mockHandler struct {
	enabled bool
	handled bool
	err     error
}

var (
	errHandlerOne      = errors.New("handler one failed")
	errHandlerTwo      = errors.New("handler two failed")
	errDisabledHandler = errors.New("disabled handler ran")
)

func (m *mockHandler) Enabled(_ context.Context, _ slog.Level) bool {
	return m.enabled
}

func (m *mockHandler) Handle(_ context.Context, _ slog.Record) error {
	m.handled = true

	return m.err
}

func (m *mockHandler) WithAttrs(_ []slog.Attr) slog.Handler {
	return m
}

func (m *mockHandler) WithGroup(_ string) slog.Handler {
	return m
}
