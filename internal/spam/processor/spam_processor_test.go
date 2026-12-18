package processor

import (
	"context"
	"testing"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
	"github.com/redis/go-redis/v9"
)

type cachedResponse struct{ data string }

func (*cachedResponse) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*cachedResponse) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (c *cachedResponse) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "get":
			cmd.(*redis.StringCmd).SetVal(c.data)
		case "set":
			c.data = string(cmd.Args()[2].([]byte))
		}
		return nil
	}
}

type scoringStub struct{ calls int }

func (s *scoringStub) ProcessMessage(context.Context, *structs.Message) (string, error) {
	s.calls++
	return `{"spam_score":0.1,"value_score":0,"reasoning":"greeting"}`, nil
}

func TestRefreshLegacyCacheWithValueScore(t *testing.T) {
	db := redis.NewClient(&redis.Options{})
	t.Cleanup(func() { _ = db.Close() })
	db.AddHook(&cachedResponse{data: `{"spam_score":0.05,"reasoning":"legacy"}`})
	provider := &scoringStub{}
	p := NewSpamProcessor(provider, db)
	message := &structs.Message{Text: "Здравствуйте"}
	for _, wantHit := range []bool{false, true} {
		got, err := p.CheckForSpam(t.Context(), message, true)
		if err != nil || got.FromCache != wantHit || got.SpamScore != 0.1 || got.ValueScore == nil || *got.ValueScore != 0 {
			t.Fatalf("want cache hit %v: got %+v, error %v", wantHit, got, err)
		}
	}
	if provider.calls != 1 {
		t.Fatalf("got %d model calls, want one", provider.calls)
	}
}
