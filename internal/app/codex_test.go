package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"image/color"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

func TestGenerateCodexImageReferenceTypes(t *testing.T) {
	refs := [][]byte{referenceJPEGWithExif(t), webReferenceFixture(t), markupTestPNG(t, 1, 1, color.NRGBA{A: 255})}
	client := &UpstreamClient{token: "test-token", client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Input []struct {
				Content []struct {
					URL string `json:"image_url"`
				}
			}
			Tools []struct{ Action string }
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Input) != 1 || len(body.Input[0].Content) != 4 || len(body.Tools) != 1 || body.Tools[0].Action != "edit" {
			t.Fatalf("unexpected edit request")
		}
		for i, mime := range []string{"image/jpeg", "image/webp", "image/png"} {
			if body.Input[0].Content[i+1].URL != "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(refs[i]) {
				t.Errorf("reference %d: expected unchanged %s bytes and matching MIME", i+1, mime)
			}
		}
		return upstreamTestResponse(200, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"image_generation_call\",\"result\":\"aW1hZ2U=\"}}\n\ndata: [DONE]\n\n"), nil
	})}
	if _, err := client.GenerateImage(t.Context(), "edit", "gpt-image-2", "", "2k", refs, imageGenerationOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateCodexImageRequest(t *testing.T) {
	client := &UpstreamClient{
		token: "test-token",
		client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/backend-api/codex/responses" {
				t.Fatalf("request path = %q", req.URL.Path)
			}
			var body struct {
				Model string `json:"model"`
				Tools []struct {
					Action       string `json:"action"`
					Quality      string `json:"quality"`
					OutputFormat string `json:"output_format"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Model != codexResponsesModel || len(body.Tools) != 1 || body.Tools[0].Action != "generate" || body.Tools[0].Quality != "auto" || body.Tools[0].OutputFormat != "png" {
				t.Fatalf("unexpected Codex request: %+v", body)
			}
			return upstreamTestResponse(200, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"image_generation_call\",\"result\":\"aW1hZ2U=\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":34,\"total_tokens\":46}}}\n\ndata: [DONE]\n\n"), nil
		}),
	}
	result, err := client.GenerateCodexImage(context.Background(), "A blue cup", "plus-codex-gpt-image-2", "1024x1024", nil)
	if err != nil || len(result) != 1 || string(result[0].Bytes) != "image" {
		t.Fatalf("Codex image result = %+v, err = %v", result, err)
	}
	if result[0].Usage["total_tokens"] != float64(46) {
		t.Fatalf("Codex image usage = %+v", result[0].Usage)
	}
}

func TestCodexFailureMessageFromFailedResponse(t *testing.T) {
	event := map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"error": map[string]any{"message": "image tool rejected the request"},
		},
	}
	if got := codexFailureMessage(event); got != "image tool rejected the request" {
		t.Fatalf("failure message = %q", got)
	}
}
