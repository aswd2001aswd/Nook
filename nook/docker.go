package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Docker talks to the Docker Engine HTTP API over its unix socket.
type Docker struct {
	client *http.Client
	sock   string
}

var idRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func newDocker(sock string) *Docker {
	return &Docker{sock: sock, client: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sock)
		},
	}}}
}

func (d *Docker) do(method, path string, body any) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://docker/v1.41"+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return d.client.Do(req)
}

// call performs a request and decodes a JSON reply; non-2xx becomes an error.
func (d *Docker) call(method, path string, body, out any) error {
	resp, err := d.do(method, path, body)
	if err != nil {
		return fmt.Errorf("Docker is not reachable. Check that it is running and that Nook can read %s.", d.sock)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct{ Message string }
		json.Unmarshal(data, &e)
		if e.Message == "" {
			e.Message = resp.Status
		}
		return fmt.Errorf("%s", e.Message)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

type Container struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Image          string              `json:"image"`
	State          string              `json:"state"`
	Status         string              `json:"status"`
	Ports          []int               `json:"ports"` // published host ports
	App            string              `json:"app,omitempty"`
	ComposeProject string              `json:"compose_project,omitempty"`
	AppDataFolder  string              `json:"-"`
	Created        int64               `json:"created"`
	Resources      *ContainerResources `json:"resources,omitempty"`
	ResourceError  string              `json:"resource_error,omitempty"`
}

type ContainerResources struct {
	CPUPercent      float64 `json:"cpu_percent"`
	CPUAvailable    bool    `json:"cpu_available"`
	MemoryUsage     uint64  `json:"memory_usage"`
	MemoryLimit     uint64  `json:"memory_limit"`
	MemoryAvailable bool    `json:"memory_available"`
}

type dockerContainerStats struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64   `json:"total_usage"`
			PerCPU     []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     uint64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

func (d *Docker) list() ([]Container, error) {
	var raw []struct {
		ID      string
		Names   []string
		Image   string
		State   string
		Status  string
		Created int64
		Labels  map[string]string
		Ports   []struct{ PublicPort int }
	}
	if err := d.call("GET", "/containers/json?all=1", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(raw))
	for _, c := range raw {
		item := Container{
			ID: c.ID[:12], Image: c.Image, State: c.State, Status: c.Status, Created: c.Created,
			App: c.Labels["nook.app"], ComposeProject: c.Labels["com.docker.compose.project"],
			AppDataFolder: c.Labels["nook.app-data-folder"],
		}
		if len(c.Names) > 0 {
			item.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		seen := map[int]bool{}
		for _, p := range c.Ports {
			if p.PublicPort > 0 && !seen[p.PublicPort] {
				seen[p.PublicPort] = true
				item.Ports = append(item.Ports, p.PublicPort)
			}
		}
		sort.Ints(item.Ports)
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d *Docker) listHandler(w http.ResponseWriter, r *http.Request) {
	list, err := d.list()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if r.URL.Query().Get("resources") == "1" {
		d.addContainerResources(list)
	}
	writeJSON(w, 200, list)
}

func (d *Docker) addContainerResources(containers []Container) {
	const maxConcurrentStats = 8
	semaphore := make(chan struct{}, maxConcurrentStats)
	var wg sync.WaitGroup
	for i := range containers {
		if containers[i].State != "running" {
			continue
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			resources, err := d.containerResources(containers[index].ID)
			if err != nil {
				containers[index].ResourceError = err.Error()
				return
			}
			containers[index].Resources = &resources
		}(i)
	}
	wg.Wait()
}

func (d *Docker) containerResources(id string) (ContainerResources, error) {
	var stats dockerContainerStats
	if err := d.call("GET", "/containers/"+id+"/stats?stream=false", nil, &stats); err != nil {
		return ContainerResources{}, err
	}
	resources := ContainerResources{
		MemoryUsage:     stats.MemoryStats.Usage,
		MemoryLimit:     stats.MemoryStats.Limit,
		MemoryAvailable: stats.MemoryStats.Limit > 0,
	}
	cache, ok := stats.MemoryStats.Stats["total_inactive_file"]
	if !ok {
		cache, ok = stats.MemoryStats.Stats["inactive_file"]
	}
	if !ok {
		cache = stats.MemoryStats.Stats["cache"]
	}
	if cache >= resources.MemoryUsage {
		resources.MemoryUsage = 0
	} else {
		resources.MemoryUsage -= cache
	}

	if stats.CPUStats.CPUUsage.TotalUsage >= stats.PreCPUStats.CPUUsage.TotalUsage &&
		stats.CPUStats.SystemCPUUsage > stats.PreCPUStats.SystemCPUUsage {
		cpus := stats.CPUStats.OnlineCPUs
		if cpus == 0 {
			cpus = uint64(len(stats.CPUStats.CPUUsage.PerCPU))
		}
		if cpus > 0 {
			cpuDelta := stats.CPUStats.CPUUsage.TotalUsage - stats.PreCPUStats.CPUUsage.TotalUsage
			systemDelta := stats.CPUStats.SystemCPUUsage - stats.PreCPUStats.SystemCPUUsage
			resources.CPUPercent = float64(cpuDelta) / float64(systemDelta) * float64(cpus) * 100
			resources.CPUAvailable = true
		}
	}
	return resources, nil
}

func (d *Docker) actionHandler(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	if !idRe.MatchString(id) || (action != "start" && action != "stop" && action != "restart") {
		writeErr(w, 400, "Invalid container or action.")
		return
	}
	if err := d.call("POST", "/containers/"+id+"/"+action, nil, nil); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (d *Docker) removeHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, 400, "Invalid container.")
		return
	}
	if err := d.call("DELETE", "/containers/"+id+"?force=1", nil, nil); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (d *Docker) logsHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, 400, "Invalid container.")
		return
	}
	tail := 200
	if n, err := strconv.Atoi(r.URL.Query().Get("tail")); err == nil && n > 0 && n <= 5000 {
		tail = n
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}, "timestamps": {"1"}}
	resp, err := d.do("GET", "/containers/"+id+"/logs?"+q.Encode(), nil)
	if err != nil {
		writeErr(w, 503, "Docker is not reachable.")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		writeErr(w, 502, "Could not read logs.")
		return
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(demuxLogs(data))
}

// demuxLogs strips Docker's 8-byte stream headers. Containers started with a TTY
// return raw text, so anything that doesn't look like a header is passed through.
func demuxLogs(b []byte) []byte {
	if len(b) < 8 || b[0] > 2 || b[1] != 0 || b[2] != 0 || b[3] != 0 {
		return b
	}
	var out bytes.Buffer
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		b = b[8:]
		if n > len(b) {
			n = len(b)
		}
		out.Write(b[:n])
		b = b[n:]
	}
	return out.Bytes()
}
