package scheduler

// QA-R3 回归：ClassClient 上游错误不得再被泛化成 "client error"。
// 严格模型（如 DeepCat/deepseek-flash）对非本模型签发 tool_call_id 的 400 拒绝，
// 其真实原因必须到达客户端，否则无法排查。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestIntegration_ClientErrorUnmasked(t *testing.T) {
	log := newTestLogger()
	reg := NewRegistry()
	routes := []*ModelRoute{{
		Model: "deepseek-flash", MaxConcurrency: 10,
		Endpoints: []*Endpoint{
			{Provider: "openai", KeyID: "key-1", KeyValue: "v", Weight: 1.0, Enabled: true, Models: []ModelKey{"*"}, Concurrency: 100, ModelUrls: map[uint16]string{1: "https://upstream.test"}},
		},
	}}
	reg.Replace(routes)

	cfg := DefaultConfig()
	cfg.Log = log
	sch := New(cfg, reg, NoopObservability())
	client := newMockClient()
	client.QueueErrors("key-1", &UpstreamError{
		Status:  http.StatusBadRequest,
		Message: `{"error":{"message":"tool_call_id not issued by this model","type":"invalid_request_error"}}`,
	})
	sch.RegisterClients(map[ProviderID]ProviderClient{"openai": client})

	_, err := sch.Schedule(context.Background(), Invoke{Model: "deepseek-flash", Body: []byte(`{`)})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var se *SchedError
	if !errors.As(err, &se) {
		t.Fatalf("expected *SchedError, got %T: %v", err, err)
	}
	if se.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", se.Status)
	}
	if se.Message == "client error" {
		t.Errorf("message must not stay the generic %q (QA-R3)", se.Message)
	}
	if !strings.Contains(se.Message, "tool_call_id not issued by this model") {
		t.Errorf("message must carry the real upstream reason, got %q", se.Message)
	}
	// ClassClient 不重试：上游只应被调用一次。
	if n := client.callCount("key-1"); n != 1 {
		t.Errorf("client calls = %d, want 1 (client-class errors must not retry)", n)
	}
}

func TestIntegration_CancelErrorKeepsGenericMessage(t *testing.T) {
	log := newTestLogger()
	reg := NewRegistry()
	routes := []*ModelRoute{{
		Model: "deepseek-flash", MaxConcurrency: 10,
		Endpoints: []*Endpoint{
			{Provider: "openai", KeyID: "key-1", KeyValue: "v", Weight: 1.0, Enabled: true, Models: []ModelKey{"*"}, Concurrency: 100, ModelUrls: map[uint16]string{1: "https://upstream.test"}},
		},
	}}
	reg.Replace(routes)

	cfg := DefaultConfig()
	cfg.Log = log
	sch := New(cfg, reg, NoopObservability())
	client := newMockClient()
	client.QueueErrors("key-1", context.Canceled)
	sch.RegisterClients(map[ProviderID]ProviderClient{"openai": client})

	_, err := sch.Schedule(context.Background(), Invoke{Model: "deepseek-flash", Body: []byte(`{`)})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var se *SchedError
	if !errors.As(err, &se) {
		t.Fatalf("expected *SchedError, got %T: %v", err, err)
	}
	if se.Class != ClassCancel {
		t.Errorf("class = %v, want cancel", se.Class)
	}
	if se.Message != "client error" {
		t.Errorf("cancel-class message = %q, want generic %q (unchanged behavior)", se.Message, "client error")
	}
}

// clientErrorMessage / trimUpstreamErrBody 单元覆盖。
func TestClientErrorMessage(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		class ErrorClass
		want  string
	}{
		{
			name:  "upstream 4xx carries real body",
			err:   &UpstreamError{Status: 400, Message: `{"error":{"message":"bad tool_call_id"}}`},
			class: ClassClient,
			want:  `upstream error (status 400): {"error":{"message":"bad tool_call_id"}}`,
		},
		{
			name:  "empty body placeholder",
			err:   &UpstreamError{Status: 422, Message: "   "},
			class: ClassClient,
			want:  "upstream error (status 422): empty upstream error body",
		},
		{
			name:  "cancel keeps generic",
			err:   context.Canceled,
			class: ClassCancel,
			want:  "client error",
		},
		{
			name:  "no upstream error keeps generic",
			err:   errors.New("boom"),
			class: ClassClient,
			want:  "client error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clientErrorMessage(tc.err, tc.class); got != tc.want {
				t.Errorf("clientErrorMessage() = %q, want %q", got, tc.want)
			}
		})
	}

	// 超长错误体截断。
	long := strings.Repeat("x", 5000)
	got := clientErrorMessage(&UpstreamError{Status: 400, Message: long}, ClassClient)
	if !strings.Contains(got, "...[truncated]") || len(got) > 4200 {
		t.Errorf("expected truncated message, len=%d", len(got))
	}
}
