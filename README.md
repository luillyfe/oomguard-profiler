# oomguard-profiler

Render service #2 in the SuperPlane kill-switch canvas. The canvas calls this
worker after the threshold breach; it fetches a live heap profile from the
target service, parses it in-process, and returns the top allocators by in-use
space — as structured JSON and as a pprof-style text digest the LLM component
reads directly.

It uses `github.com/google/pprof/profile` to parse the protobuf rather than
shelling out to `go tool pprof`, so the runtime image is small and static and
needs no Go toolchain at runtime.

## API

`POST /profile`

```json
{ "target": "http://oomguard-leaker:8080", "top_n": 12 }
```

or supply the full URL directly:

```json
{ "pprof_url": "http://oomguard-leaker:8080/debug/pprof/heap" }
```

`gc=1` is added automatically so `inuse_space` reflects genuinely live memory.

Response:

```json
{
  "sample_type": "inuse_space",
  "total_inuse_mb": 120.0,
  "top": [
    { "function": "main.(*app).writeHandler", "file": ".../main.go", "line": 129,
      "flat_mb": 120.0, "flat_pct": 100.0, "cum_mb": 120.0, "cum_pct": 100.0 }
  ],
  "digest": "Profile: inuse_space  Total in-use: 120.0MB\nflat ... function\n120.0MB 100.0% ... main.(*app).writeHandler  main.go:129\n...",
  "source": "http://oomguard-leaker:8080/debug/pprof/heap?gc=1",
  "captured_at": "2026-05-30T22:05:00Z"
}
```

Feed `digest` to the LLM component as the diagnosis input; keep `top` for the
Console/structured logic.

`GET /healthz` — liveness.

## Run locally

```sh
go run .            # listens on :8080
# with the leaker running on :8090:
curl -XPOST localhost:8080/profile -H 'Content-Type: application/json' \
  -d '{"target":"http://localhost:8090","top_n":6}'
```

## Deploy on Render

Build with the included `Dockerfile`. Reach the leaker over its Render
**internal** URL (same region). Set `WORKER_TOKEN` to match a SuperPlane secret
if you want the endpoint authenticated.

## Notes on flat vs cum

- `flat` = bytes where the function is the leaf frame — "this function did the
  allocating." Sorted by flat, so the top row is the actual allocation site.
- `cum` = bytes for any sample whose stack includes the function — useful for
  seeing the call path that led there.
- Each function is counted once per sample for cum (no recursion double-count).
