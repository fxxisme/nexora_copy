package app

import (
	"context"
	"encoding/json"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

func TestWebImageSizeUsesMetadataAndPreservesPrompt(t *testing.T) {
	for _, tc := range []struct{ size, ratio string }{{"1024x1024", "1:1"}, {"1536x1024", "4:3"}, {"1024x1536", "3:4"}, {"1920x1080", "16:9"}, {"1080x1920", "9:16"}, {"9:16", "9:16"}, {"auto", ""}, {"0x100", ""}, {"NaNx100", ""}} {
		t.Run(tc.size, func(t *testing.T) {
			const prompt = "a red bicycle"
			client := &UpstreamClient{client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
				var payload map[string]any
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				messages := payload["messages"].([]any)
				if len(messages) != 1 || messages[0].(map[string]any)["author"].(map[string]any)["role"] != "user" {
					t.Fatal("unexpected system message")
				}
				message := messages[0].(map[string]any)
				parts := message["content"].(map[string]any)["parts"].([]any)
				if len(parts) != 1 || parts[0] != prompt {
					t.Fatalf("size changed prompt: %v", parts)
				}
				meta := message["metadata"].(map[string]any)
				settings, _ := meta["image_generation_settings"].(map[string]any)
				if tc.ratio == "" {
					if settings != nil {
						t.Fatal("invalid size should omit settings")
					}
				} else if settings["aspect_ratio"] != tc.ratio || settings["image_count"] != float64(1) {
					t.Fatalf("settings=%v", settings)
				}
				hints := meta["system_hints"].([]any)
				if len(hints) != 1 || hints[0] != "picture_v2" {
					t.Fatal("image hint missing")
				}
				return upstreamTestResponse(200, "data: [DONE]\n\n"), nil
			})}
			response, err := client.startImage(context.Background(), buildWebImagePrompt(prompt, ""), "gpt-image-2", chatRequirements{}, "", nil, tc.size)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
		})
	}
}
