package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Latest returns up to n samples, newest first.
func (t *PlaybackLatencyTracker) Latest(n int) []PlaybackLatencySample {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]PlaybackLatencySample, 0, n)
	for i := len(t.samples) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, t.samples[i])
	}
	return out
}

func (t *PlaybackLatencyTracker) Count() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.samples)
}

// ClearSamples drops the sample window (pending prequeue state is retained so
// in-flight playbacks still complete a sample).
func (t *PlaybackLatencyTracker) ClearSamples() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.samples = nil
}

type latencyStat struct {
	Min int64 `json:"minMs"`
	P50 int64 `json:"p50Ms"`
	P95 int64 `json:"p95Ms"`
	Max int64 `json:"maxMs"`
	Avg int64 `json:"avgMs"`
	N   int   `json:"n"`
}

type LatencyStats struct {
	TotalMs        latencyStat `json:"totalMs"`
	PrequeueMs     latencyStat `json:"prequeueMs"`
	HLSCreateMs    latencyStat `json:"hlsCreateMs"`
	FFmpegWarmupMs latencyStat `json:"ffmpegWarmupMs"`
	ServeWaitMs    latencyStat `json:"serveWaitMs"`
}

type PlaybackLatencySnapshot struct {
	Samples  []PlaybackLatencySample `json:"samples"`
	Total    int                     `json:"total"`
	Complete int                     `json:"complete"`
	Stats    LatencyStats            `json:"stats"`
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return -1
	}
	idx := int(float64(len(sorted)) * p)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func statFor(values []int64) latencyStat {
	if len(values) == 0 {
		return latencyStat{Min: -1, P50: -1, P95: -1, Max: -1, Avg: -1}
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum int64
	for _, v := range values {
		sum += v
	}
	return latencyStat{
		Min: sorted[0],
		P50: percentile(sorted, 0.50),
		P95: percentile(sorted, 0.95),
		Max: sorted[len(sorted)-1],
		Avg: sum / int64(len(values)),
		N:   len(values),
	}
}

func (t *PlaybackLatencyTracker) Snapshot(limit int) PlaybackLatencySnapshot {
	if t == nil {
		return PlaybackLatencySnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	snap := PlaybackLatencySnapshot{Total: len(t.samples)}
	var totalVals, prequeueVals, hlsVals, warmupVals, serveVals []int64
	for _, s := range t.samples {
		if s.Complete {
			snap.Complete++
		}
		// Aggregate each phase from whatever the sample actually measures. A
		// prequeue-only sample (native SDR playback — no HLS segment) still has a
		// real prequeueMs, and a session that reused a ready prequeue still has
		// real hlsCreate/ffmpegWarmup/serveWait/total. Only the fully-correlated
		// ones count toward snap.Complete. Gating the stats on Complete alone is
		// what left every p50/p95 chip at -1ms whenever the bench was resolving
		// SDR releases.
		if s.TotalMs >= 0 {
			totalVals = append(totalVals, s.TotalMs)
		}
		if s.PrequeueMs >= 0 {
			prequeueVals = append(prequeueVals, s.PrequeueMs)
		}
		if s.HLSCreateMs >= 0 {
			hlsVals = append(hlsVals, s.HLSCreateMs)
		}
		if s.FFmpegWarmupMs >= 0 {
			warmupVals = append(warmupVals, s.FFmpegWarmupMs)
		}
		if s.ServeWaitMs >= 0 {
			serveVals = append(serveVals, s.ServeWaitMs)
		}
	}
	snap.Stats = LatencyStats{
		TotalMs:        statFor(totalVals),
		PrequeueMs:     statFor(prequeueVals),
		HLSCreateMs:    statFor(hlsVals),
		FFmpegWarmupMs: statFor(warmupVals),
		ServeWaitMs:    statFor(serveVals),
	}

	// Newest-first window.
	out := t.samples
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	rev := make([]PlaybackLatencySample, len(out))
	for i := range out {
		rev[len(out)-1-i] = out[i]
	}
	snap.Samples = rev
	return snap
}

// ---------------------------------------------------------------------------
// Admin surface: JSON endpoint + cache flush (cold-test support) + mini page.
// ---------------------------------------------------------------------------

// LatencyWindowResponse is the JSON body of the latency-window endpoint
// (ServePlaybackLatencyJSON). Field names mirror what the page's JS reads.
type LatencyWindowResponse struct {
	Samples  []PlaybackLatencySample `json:"samples"`
	Total    int                     `json:"total"`
	Complete int                     `json:"complete"`
	Stats    LatencyStats            `json:"stats"`
}

// LatencyClearResponse is the JSON body of the clear-samples endpoint.
type LatencyClearResponse struct {
	Cleared bool `json:"cleared"`
}

// PlaybackLatencyAdmin exposes the latency window to the admin surface. The
// tracker is populated passively by the playback path; this type only serves
// the samples (page + JSON) and the sample-window clear.
type PlaybackLatencyAdmin struct {
	tracker *PlaybackLatencyTracker
}

func NewPlaybackLatencyAdmin(tracker *PlaybackLatencyTracker) *PlaybackLatencyAdmin {
	return &PlaybackLatencyAdmin{tracker: tracker}
}

// ServePlaybackLatencyJSON renders the latest samples + aggregate stats.
func (a *PlaybackLatencyAdmin) ServePlaybackLatencyJSON(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &limit); err != nil || limit <= 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(LatencyWindowResponse(a.tracker.Snapshot(limit)))
}

// ServeLatencyPage renders a small self-contained admin page for watching the
// click→first-frame numbers.
func (a *PlaybackLatencyAdmin) ServeLatencyPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, latencyPageHTML)
}

// ClearLatencySamples drops the sample window.
func (a *PlaybackLatencyAdmin) ClearLatencySamples(w http.ResponseWriter, r *http.Request) {
	if a.tracker != nil {
		a.tracker.ClearSamples()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(LatencyClearResponse{Cleared: true})
}

const latencyPageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Playback Latency</title>
<style>
  body { font-family: ui-monospace, Menlo, monospace; font-size: 13px; background: #111; color: #ddd; margin: 24px; }
  h1 { font-size: 18px; color: #fff; }
  .chips { display: flex; gap: 12px; flex-wrap: wrap; margin: 12px 0 18px; }
  .chip { background: #1d2733; border: 1px solid #2e3c4d; border-radius: 8px; padding: 8px 14px; }
  .chip b { color: #7fd4ff; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: right; padding: 5px 10px; border-bottom: 1px solid #26303b; }
  th { color: #8aa0b4; font-weight: 600; position: sticky; top: 0; background: #111; }
  td.l, th.l { text-align: left; }
  .muted { color: #8aa0b4; }
  .good { color: #6fdc8c; } .slow { color: #ffc76f; } .bad { color: #ff7b7b; }
  button { background: #27445f; color: #fff; border: none; border-radius: 6px; padding: 8px 14px; cursor: pointer; }
  button.danger { background: #5f2e2e; }
  .row { display: flex; gap: 10px; align-items: center; margin-bottom: 10px; }
  .note { color: #8aa0b4; max-width: 1000px; line-height: 1.5; }
  .cands { margin-top: 3px; font-size: 11px; line-height: 1.6; color: #8aa0b4; }
  .cand { display: inline-block; margin-right: 6px; padding: 1px 6px; border-radius: 4px;
    background: #1d2733; border: 1px solid #2e3c4d; }
  .cand.probe_rejected, .cand.articles_unavailable { color: #ff9d9d; border-color: #5f2e2e; }
  .cand.adopted { color: #6fdc8c; border-color: #1f4d33; }
  .cand.superseded { color: #8aa0b4; }
</style>
</head>
<body>
<h1>Playback Latency — click → first frame</h1>
<div class="note">
  Measures the server-side path: t0 = prequeue request (click), t1 = prequeue ready,
  t2 = HLS session created, t3 = first segment on disk, t4 = first segment response.
  Native (non-HLS) clients stop at t1 (see PREQUEUE_LATENCY in server logs).
</div>
<div class="row">
  <button class="danger" onclick="clearSamples()">Clear samples</button>
</div>
<div class="chips" id="chips"></div>
<table>
  <thead><tr>
    <th class="l">#</th><th class="l">Time</th><th class="l">Title</th><th class="l">Service</th>
    <th>Total ms</th><th>Prequeue ms</th><th>HLS create ms</th><th>FFmpeg warmup ms</th><th>Serve wait ms</th><th>Complete</th>
  </tr></thead>
  <tbody id="rows"></tbody>
</table>

<script>
async function api(path, opts) {
  const res = await fetch(path, opts);
  if (!res.ok) throw new Error(path + " -> " + res.status);
  return res.json();
}
function cls(ms) { if (ms < 0) return "muted"; if (ms < 5000) return "good"; if (ms < 15000) return "slow"; return "bad"; }
function fmtMs(ms) { return ms < 0 ? "–" : String(ms); }
function fmtTime(t) {
  if (!t) return "–";
  const d = new Date(t);
  return d.toLocaleTimeString() + "." + String(d.getMilliseconds()).padStart(3, "0");
}
async function refresh() {
  try {
    const snap = await api("/admin/api/latency?limit=60");
    const s = snap.stats;
    const chipData = [
      ["samples", snap.total], ["complete", snap.complete],
      ["total p50", s.totalMs.p50Ms + "ms"], ["total p95", s.totalMs.p95Ms + "ms"],
      ["total max", s.totalMs.maxMs + "ms"],
      ["prequeue p50", s.prequeueMs.p50Ms + "ms"], ["ffmpeg warmup p50", s.ffmpegWarmupMs.p50Ms + "ms"],
    ];
    document.getElementById("chips").innerHTML = chipData.map(function (c) {
      return '<div class="chip">' + c[0] + ": <b>" + c[1] + "</b></div>";
    }).join("");
    var rows = snap.samples.map(function (x) {
      var note = (x.notes || []).join("; ");
      var title = x.titleName || "–";
      var prov = x.serviceProvider ? " (" + escapeHtml(x.serviceProvider) + ")" : "";
      var when = fmtTime(x.firstSegmentSentAt || x.clientRequestedAt);
      var cands = (x.candidates || []).map(function (c) {
        return '<span class="cand ' + c.outcome + '" title="' + escapeHtml(c.releaseName || "") + '">' +
          '#' + c.index + '·' + c.outcome + '·' + fmtMs(c.durationMs) + 'ms</span>';
      }).join("");
      return '<tr>' +
        '<td class="l muted">' + x.id + '</td>' +
        '<td class="l muted" title="' + note + '">' + when + '</td>' +
        '<td class="l">' + escapeHtml(title) + (cands ? '<div class="cands">' + cands + '</div>' : '') + '</td>' +
        '<td class="l muted">' + (x.serviceType || "–") + prov + '</td>' +
        '<td class="' + cls(x.totalMs) + '">' + fmtMs(x.totalMs) + '</td>' +
        '<td class="' + cls(x.prequeueMs) + '">' + fmtMs(x.prequeueMs) + '</td>' +
        '<td class="' + cls(x.hlsCreateMs) + '">' + fmtMs(x.hlsCreateMs) + '</td>' +
        '<td class="' + cls(x.ffmpegWarmupMs) + '">' + fmtMs(x.ffmpegWarmupMs) + '</td>' +
        '<td class="' + cls(x.serveWaitMs) + '">' + fmtMs(x.serveWaitMs) + '</td>' +
        '<td>' + (x.complete ? "✅" : "–") + '</td>' +
      '</tr>';
    }).join("");
    document.getElementById("rows").innerHTML = rows;
  } catch (e) {
    document.getElementById("rows").innerHTML = '<tr><td colspan="10" class="muted">' + e + '</td></tr>';
  }
}
function escapeHtml(s) { const d = document.createElement("div"); d.textContent = s; return d.innerHTML; }
async function clearSamples() {
  try { await api("/admin/api/latency/clear", { method: "POST" }); refresh(); }
  catch (e) { alert("clear failed: " + e); }
}
setInterval(refresh, 2500);
refresh();
</script>
</body>
</html>
`
