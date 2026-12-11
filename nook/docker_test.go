package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestContainerListIncludesResourceMetricsWhenRequested(t *testing.T) {
	const containerID = "123456789012345678901234"
	statsRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.41/containers/json" && r.URL.Query().Get("all") == "1":
			_, _ = io.WriteString(w, `[{"Id":"`+containerID+`","Names":["/nook-media"],"Image":"example/media","State":"running"},{"Id":"stopped123456789","Names":["/nook-old"],"Image":"example/old","State":"exited"}]`)
		case r.URL.Path == "/v1.41/containers/123456789012/stats":
			statsRequests++
			if r.URL.Query().Get("stream") != "false" {
				t.Errorf("stats stream = %q, want false", r.URL.Query().Get("stream"))
			}
			_, _ = io.WriteString(w, `{
				"cpu_stats":{"cpu_usage":{"total_usage":200,"percpu_usage":[100,100]},"system_cpu_usage":2000,"online_cpus":2},
				"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000},
				"memory_stats":{"usage":1000,"limit":2000,"stats":{"inactive_file":200}}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	d := &Docker{client: dockerTestClient(t, server)}
	response := httptest.NewRecorder()
	d.listHandler(response, httptest.NewRequest(http.MethodGet, "/api/containers?resources=1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", response.Code, response.Body.String())
	}
	var containers []Container
	if err := json.Unmarshal(response.Body.Bytes(), &containers); err != nil {
		t.Fatal(err)
	}
	if statsRequests != 1 || len(containers) != 2 {
		t.Fatalf("stats requests = %d, containers = %d", statsRequests, len(containers))
	}
	resources := containers[0].Resources
	if resources == nil || !resources.CPUAvailable || resources.CPUPercent != 20 ||
		!resources.MemoryAvailable || resources.MemoryUsage != 800 || resources.MemoryLimit != 2000 {
		t.Fatalf("running container resources = %#v", resources)
	}
	if containers[1].Resources != nil {
		t.Fatalf("stopped container has resources: %#v", containers[1].Resources)
	}
}
