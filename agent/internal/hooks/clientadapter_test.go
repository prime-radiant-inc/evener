package hooks

import (
	"context"
	"testing"

	"primeradiant.com/evener/llm"
)

// Verify that clientAdapter implements promptHookClient at compile time.
var _ promptHookClient = clientAdapter{}

// TestClientAdapterGenerate verifies that clientAdapter.Generate delegates to
// the wrapped client's Complete. The promptHookClient check is the package-level
// compile-time assertion above.
func TestClientAdapterGenerate(t *testing.T) {
	calls := 0
	client := llm.NewClient()
	client.Register(&fakeProviderAdapter{
		name: "fake",
		completeFn: func(ctx context.Context, req llm.Request) (llm.Response, error) {
			calls++
			return llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hello from fake"}},
				},
			}, nil
		},
	})
	ca := clientAdapter{client}
	resp, err := ca.Generate(context.Background(), llm.Request{
		Model:    "any-model",
		Provider: "fake",
		Messages: []llm.Message{llm.User("test")},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 Complete call, got %d", calls)
	}
	if resp.Message.Text() != "hello from fake" {
		t.Errorf("response text = %q, want %q", resp.Message.Text(), "hello from fake")
	}
}

// fakeProviderAdapter is a minimal llm.ProviderAdapter for testing.
type fakeProviderAdapter struct {
	name       string
	completeFn func(ctx context.Context, req llm.Request) (llm.Response, error)
}

func (f *fakeProviderAdapter) Name() string { return f.name }
func (f *fakeProviderAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return f.completeFn(ctx, req)
}
func (f *fakeProviderAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, nil
}
