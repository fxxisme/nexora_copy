package app

import (
	"context"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

func TestAccountCheckURLUsesClientTimezoneOffset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		zone   string
		offset string
	}{
		{name: "utc", zone: "UTC", offset: "0"},
		{name: "shanghai", zone: "Asia/Shanghai", offset: "-480"},
		{name: "los angeles", zone: "America/Los_Angeles", offset: "480"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checked bool
			client := &UpstreamClient{
				token:    "token",
				timezone: tc.zone,
				client: upstreamDoerFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case accountMePath:
						return upstreamTestResponse(200, `{"email":"user@example.com"}`), nil
					case "/backend-api/conversation/init":
						return upstreamTestResponse(200, `{"limits_progress":[]}`), nil
					case accountCheckPath:
						checked = true
						if got := req.URL.Query().Get("timezone_offset_min"); got != tc.offset {
							t.Fatalf("timezone_offset_min = %q, want %q", got, tc.offset)
						}
						return upstreamTestResponse(200, `{"accounts":{"default":{"account":{"plan_type":"free"}}}}`), nil
					default:
						t.Fatalf("unexpected upstream path %s", req.URL.Path)
						return nil, nil
					}
				}),
			}
			if _, err := client.GetUserInfo(context.Background()); err != nil {
				t.Fatalf("GetUserInfo: %v", err)
			}
			if !checked {
				t.Fatal("account check request was not sent")
			}
		})
	}
}
