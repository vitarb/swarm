package inference

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// complete takes only display data prepared by the caller. Never send
// a job envelope, a caller-provided prompt or credentials to the model.
func complete(ctx context.Context, getenv func(string) string, summaryModel, system string, input any, maxTokens int) string {
	data, err := json.Marshal(input)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	for _, e := range endpoints(getenv) {
		if e.selector != summaryModel {
			continue
		}
		body, _ := json.Marshal(map[string]any{
			"model": e.alias, "stream": false, "temperature": 0, "max_tokens": maxTokens,
			"chat_template_kwargs": map[string]bool{"enable_thinking": false, "preserve_thinking": true},
			"messages": []map[string]string{
				{"role": "system", "content": system},
				{"role": "user", "content": string(data)},
			},
		})
		// Never trust the earlier inventory snapshot for admission.
		if m := e.probe(ctx, summaryModel, true); !m.CanSummarize() || m.Busy != 0 {
			return ""
		}
		var reply struct {
			Model   string
			Choices []struct {
				Finish  string `json:"finish_reason"`
				Message struct {
					Role, Content string
					Tools         []json.RawMessage `json:"tool_calls"`
				}
			}
		}
		if request(ctx, e.origin+"/v1/chat/completions?autoload=false", body, &reply) != "" ||
			reply.Model != e.alias || len(reply.Choices) != 1 {
			return ""
		}
		c := reply.Choices[0]
		if c.Finish != "stop" || c.Message.Role != "assistant" || len(c.Message.Tools) != 0 {
			return ""
		}
		return c.Message.Content
	}
	return ""
}

func singleLine(s string, limit int) bool {
	return len(s) <= limit*utf8.UTFMax && utf8.RuneCountInString(s) <= limit &&
		!strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) || r == utf8.RuneError })
}
