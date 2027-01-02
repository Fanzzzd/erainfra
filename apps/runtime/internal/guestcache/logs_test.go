package guestcache

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The relay answers the runner's log requests only when it is switched on. The
// second request tells: the first always reaches GitHub.
func TestInterceptorRelaysLogsOnlyWhenAsked(t *testing.T) {
	const blob = "https://blob.example/log?sig=github"
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			github := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{"logs_url": blob, "blob_storage_type": "BLOB_STORAGE_TYPE_AZURE"})
			}))
			defer github.Close()
			var ca []byte
			ic, err := Start(Config{
				CacheServiceURL:    "http://cache.example",
				RunnerToken:        "token",
				GitHubURL:          github.URL,
				GitHubTransport:    github.Client().Transport,
				InstallTrustAnchor: func(pem []byte) error { ca = pem; return nil },
				LogRelay:           on,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ic.Close(context.Background()) }()
			client := clientThrough(t, ic, ca)
			var urls [2]string
			for i := range urls {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
					cacheHostURL("/twirp/results.services.receiver.Receiver/GetStepLogsSignedBlobURL"),
					strings.NewReader(fmt.Sprintf(`{"workflow_run_backend_id":"r","workflow_job_run_backend_id":"j","step_backend_id":"s%d"}`, i)))
				if err != nil {
					t.Fatal(err)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				var answer map[string]string
				if err := json.Unmarshal(body, &answer); err != nil {
					t.Fatalf("%v: %s", err, body)
				}
				urls[i] = answer["logs_url"]
			}
			if urls[0] != blob || (urls[1] == blob) == on {
				t.Errorf("signed URLs %q with the relay on: %v", urls, on)
			}
			ic.FlushLogs(t.Context())
		})
	}
}
