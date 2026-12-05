# Code review — doclingclient (2026-12-05)

Scope: whole tree (library + CLI + `openapi.json` + tests).

Baseline: `go vet ./...` clean, `go test -race ./...` pass, coverage
**65.5% library / 27.4% CLI**. Every defect below marked *verified* was
reproduced with scratch tests during this review (scratch files removed
afterwards).

---

## 1. What the repo is

```
package doclingclient (flat, public)
  client.go    Client + Options + newRequest/doJSON/postJSON + APIError
  types.go     enums + Source/Target polymorphism + Document/Content + ConvertError
  convert.go   /v1/convert/{source,file} + Convert* convenience wrappers
  chunk.go     /v1/chunk/{hybrid,hierarchical}/{source,file}
  meta.go      /health /ready /version
  cache.go     CacheKey, FileCache (zstd JSON), ServerVersion namespacing
  formenc.go   reflection-based struct → multipart fields
cmd/docli/     cobra CLI (convert, chunk, health, ready, version) + on-disk cache
```

**Design verdict:** unusually well-made for a hand/LLM-built client. Good
decisions worth keeping:

- **Wire-first types.** `Source`/`Target` marshal themselves with a `kind`
  discriminator, so the FastAPI union stays intact; `MarshalJSON` via
  `type Alias T` avoids recursion.
- **`omitempty`/`omitzero` + `*bool`/`*float64` for "unset vs false".** The
  single most important design choice for a proxy-to-server library: server
  defaults remain authoritative. The CLI mirrors it with
  `cmd.Flags().Changed()`. Consistent and correct.
- **`Document.Contents []Content` + typed accessors** hides the wire shape but
  keeps format identity (`Content.Format()`), and round-trips through the cache
  via symmetric `MarshalJSON`/`UnmarshalJSON`.
- **Cache namespaced by server-version hash** — clever, and preserves old
  namespaces for diffing.
- **`resp.Err(partialIsError bool)`** — explicitly acknowledges "200 OK but the
  conversion failed".
- **`encodeFormFields` with `convert_`/`chunking_` prefixes** matches the
  spec's flat prefixed multipart schema exactly.
- Streaming multipart upload instead of base64 (avoids +33% on the wire);
  `CacheKey` uses a file SHA-256 instead of inlining the body.

Main structural weakness: **the response side models only the happy path**
(`ConvertDocumentResponse`, `application/json`, one in-body document).
Everything else in the spec — `application/zip`,
`PresignedUrlConvertDocumentResponse`, `timings`, async tasks — is either
silently wrong or unreachable.

---

## 2. Bugs (fixable without breaking anyone)

### B1 — Goroutine leak in every multipart call's error path ⚠️ highest severity

`convert.go:56` starts the pump goroutine **before** `newRequest` at
`convert.go:88`. If request construction fails, nothing ever reads `pr`, so the
pump blocks forever in `io.Copy` → `CreateFormFile`. Permanent leak, one per
call. Same shape in `chunk.go:151`/`chunk.go:184`.

Verified stack trace:

```
io.(*pipe).write … io.Copy … mime/multipart.(*Writer).CreateFormFile
doclingclient.(*Client).ProcessFile.func1   convert.go:78
goroutines before=2 after=3   (never released)
```

Fix (no signature change):

```go
r, err := c.newRequest(ctx, http.MethodPost, "/v1/convert/file", pr)
if err != nil {
    pw.CloseWithError(err)   // release the pump
    return nil, err
}
```

…or better: build the request first and start the goroutine only once
`c.HTTPClient.Do` is imminent. Add a regression test with
`runtime.NumGoroutine()` or `goleak`.

### B2 — Non-`inbody` targets silently return an empty success

`/v1/convert/source` can answer with `PresignedUrlConvertDocumentResponse`
(`{processing_time, num_converted, num_succeeded, num_failed}`) — exactly what
`PutTarget`/`S3Target` produce. Decoding that into `ConvertResponse` yields
**zero values, `err == nil`, and `resp.Err(false) == nil`**:

```
err=<nil> resp=&{Document:{Filename: Contents:[]} Status: Errors:[] ProcessingTime:0}
Err(false)=<nil>
```

So "convert to my PUT sink" today looks like a successful conversion with an
empty document, and `num_failed` is never surfaced.

Non-breaking fix: keep the old method's shape but make the mismatch impossible
to miss — dispatch on content type and response shape in `doJSON`, and return a
typed error when the body is JSON *and* `status == ""`:

```go
type UnexpectedResponseError struct{ Status int; ContentType string; Body string }
```

Only code that was already getting garbage can observe the change.
`num_converted/num_succeeded/num_failed` also deserves its own type
(`TargetSummary`) exposed by a new method (see D2).

### B3 — `ZipTarget` is unreachable and produces a garbage error

```
zip err=invalid character 'P' looking for beginning of value
```

`TargetKindZip`/`TargetTypeZip` are exported and documented but cannot be used.
`application/zip` is also a valid response for the chunk endpoints. Needs a
blob-returning API (D2) plus an immediate error-message fix (C2).

### B4 — The CLI caches failures forever

`main.go:389` `fc.Put(key, resp)` runs before `resp.Err(false)` is consulted, so
a `status:"failure"` response is written to the cache and replayed on every
subsequent run — the user can never get a retry without `--no-cache` or manual
`rm -rf`. Fix:

```go
if err == nil && resp.Status != doclingclient.StatusFailure {
    if perr := fc.Put(key, resp); perr != nil { … }
}
```

Strictly additive from the client contract's perspective (a cached failure was
never a useful hit). Consider making `partial_success` retention opt-in.

### B5 — Unbounded error-body read + broken-UTF-8 truncation

`client.go:126` `io.ReadAll(resp.Body)` on non-2xx: a chatty proxy error page (a
405 from example.org was captured during testing) is read in full and copied
into the error string. `truncate` (`client.go:89`) slices bytes, not runes →
invalid UTF-8 in error messages.

```go
b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
// truncate on a rune boundary:
for n > 0 && !utf8.RuneStart(s[n]) { n-- }
```

Also: `APIError{Status, Body}` has no method/path and does not parse FastAPI's
`{"detail":[{loc,msg,type}]}` — the CLI prints raw JSON for 422s. Adding fields
to `APIError` is non-breaking and turns 422s into actionable messages:

```go
type APIError struct {
    Status  int
    Body    string
    Method  string        // new
    Path    string        // new
    Headers http.Header   // new: Retry-After, X-Request-ID
}
func (e *APIError) Detail() string             // new
func AsAPIError(err error) (*APIError, bool)   // new
func IsNotFound(err error) bool                // new
```

### B6 — Path traversal via the server-reported filename

`main.go:428`:
`base := strings.TrimSuffix(doc.Filename, filepath.Ext(doc.Filename))` uses a
**remote-controlled** filename for `--output` writes.
`filename: "../../etc/x"` escapes `dir`. One-liner:
`base := filepath.Base(filepath.ToSlash(base))` plus rejecting `.`/`..`/empty.
(Cache filenames are hashed, so they are safe.)

### B7 — `--image-export-mode` default contradicts both the README and the server

- spec: `image_export_mode … defaults to Embedded`, `"default": "embedded"`
- code: `main.go:622` default `"placeholder"` → **always sent**, overriding the server
- README: `--image-export-mode | (auto) | … Server default if empty`

One of the three is wrong. Since commit `a02f94b "image-export-mode: placeholder"`
looks deliberate, the compatibility-safe action is: **fix the README** and state
that docli intentionally defaults to `placeholder` (safer/smaller output) and
that `--image-export-mode embedded` restores server behavior. Note this also
changes cache keys — worth one sentence, because `placeholder` vs `embedded` is
the difference between markdown that contains images and markdown that does not.

### B8 — `writeOutputs` doesn't do what its doc comment says

Comment: *"Errors out before writing anything if any format's content is
empty."* Reality: the check is inside the write loop, so `md` can be written and
`html` fail → half-written output set. Fix by collecting all `content` first,
then writing. (Behavior change only in the failing case, and it moves *toward*
the documented contract.)

### B9 — Option-application order / nil panic

`WithHTTPClient(nil)` → nil-deref in `doJSON`; `WithTimeout` before
`WithHTTPClient` is silently overwritten (the existing test documents the
opposite order as the working one). Guard both:

```go
func WithHTTPClient(h *http.Client) Option {
    return func(c *Client) { if h != nil { c.HTTPClient = h } }
}
```

### B10 — Weak flag validation (silently wrong requests)

`parsePageRange` (`main.go:508`) uses `fmt.Sscanf`, so `--pages 1-10abc` →
`{1,10}`; `--pages 5-1` and `--pages 0` are accepted and sent. Reject trailing
junk and `lo > hi`, `lo < 1` — this only rejects inputs that were already wrong.
Also `--from` accepts arbitrary strings (server 422s); validate against
`InputFormat` and give a nice list.

---

## 3. Code-level improvements (non-breaking)

**C1 — One response-handling path.** Today `doJSON` is used for JSON, for
`out == nil`, and (mis)used for zip. Introduce an internal `do(req, &result)`
with content-type dispatch and richer errors; keep every exported method's
signature.

**C2 — Decode errors should carry context.** Verified today: a login proxy
returning `text/html` 200 yields

```
invalid character '<' looking for beginning of value
```

Wrap it:

```
doclingclient: POST /v1/convert/source: 200 OK: unexpected content type
"text/html" (want application/json); body starts: "<html>login required</html>"
```

This is the #1 debuggability win for a tool that people point at corporate
proxies.

**C3 — RoundTripper seam (enables everything else).**

```go
func WithRoundTripper(fn func(http.RoundTripper) http.RoundTripper) Option
```

One 5-line option gives users retries, logging, OTEL instrumentation, and fault
injection in their tests — without the library taking on any dependency.
Highest leverage-per-line change available here.

**C4 — Opt-in retries.** docling-serve fronts a queue; 429/502/503 +
`Retry-After` are normal.

```go
func WithRetries(n int) Option            // default 0 → today's behavior
func WithRetryBackoff(min, max time.Duration) Option
```

Retry only requests with a replayable body (GET / `postJSON` from a `[]byte`;
never the multipart pipe — a plain `io.Reader` cannot be rewound; document
that).

**C5 — Per-call options** for headers/deadlines without constructing a second
`Client`:

```go
func (c *Client) ConvertURL(ctx context.Context, url string, opts ConvertOptions, ro ...RequestOption) (*ConvertResponse, error)
```

Variadic tail parameters are source- and link-compatible with existing calls.

**C6 — Timeout semantics.** `http.Client{Timeout: 5*time.Minute}` also bounds
body *reading*, so a huge `json_content` can fail spuriously; and the CLI
exposes no timeout at all. Prefer per-request `context` + Transport-level
deadlines (`ResponseHeaderTimeout`, `IdleConnTimeout`) and keep `Client.Timeout`
for compatibility. Add `--timeout` (default 5m) so the current default is
preserved exactly.

**C7 — Known-size uploads: set `ContentLength`.** Streaming multipart currently
uses `Transfer-Encoding: chunked`; some reverse proxies/backends are unhappy.
When all `File`s report `io.Seeker`/`Stat`, precompute the exact multipart
length and set `req.ContentLength`. Improves proxy compatibility and gives real
upload progress.

**C8 — Preserve unknown response fields.** `Document.UnmarshalJSON` drops
anything it does not know, and `ConvertDocumentResponse.timings` (a
`ProfilingItem` map — genuinely useful) is discarded. Additive:

```go
type ConvertResponse struct {
    …
    Timings map[string]json.RawMessage `json:"timings,omitempty"` // new
}
type Document struct { Filename string; Contents []Content; Extra map[string]json.RawMessage }
```

…plus a CLI `--profile` printing per-stage timings. This also future-proofs the
client against docling-serve adding `yaml`/`vtt`/`html_split_page` fields, which
today vanish without a trace.

**C9 — `ConvertOptions` escape hatch.** `ConvertOptions` is a "deliberate
subset", which means `do_formula_enrichment`, `do_code_enrichment`,
`do_picture_description`, `table_cell_matching`, `md_page_break_placeholder`,
`ocr_custom_config`, `layout_preset`, `vlm_pipeline_preset`, `*_custom_config`
are **all unreachable without a library release**. Fix once, generically:

```go
type ConvertOptions struct {
    …
    Extra map[string]any `json:"-"` // merged into options JSON; flattened as prefixed form fields
}
```

Custom `MarshalJSON` (alias-merge) + a 10-line extension in
`encodeFormFields`. Turns "wait for upstream" into "set a map key"; exactly the
pattern the server's own API (45 options) begs for.

**C10 — `Source`/`Target` symmetry.** `Target` has `Kind()` but no way to ask
"does this target produce a JSON body or a blob?" Add
`func (t ZipTarget) Produces() ResponseKind` — or a small internal switch in the
dispatcher. Prevents B3-class mistakes structurally.

**C11 — `Kind()` accessors are 0% covered**; several `MarshalJSON` variants too
(`types.go:209`, `types.go:347`). A table test over all `Source`/`Target`
implementations asserting the emitted `kind` is ~20 lines and locks the wire
contract.

**C12 — Consistency nit:** error strings mix `docling:` (client.go) and
`doclingclient:` (convert.go, cache.go). Pick one; no test asserts the prefix.

**C13 — Dead-ish helper.** `castStrings` (`types.go:596`) is only referenced by
its own test. Either use it or delete it; a generic helper that nothing calls
invites "why is this here?".

**C14 — Naming docs.** `ProcessURL`/`ProcessFile` vs
`ConvertURL`/`ConvertPath`/`ConvertReader` is the one thing new readers
consistently trip on (the README has to explain it). Renaming breaks users —
instead add a 6-line block in `doc.go`/README mapping the two families and
stating the rule: *`Process*` = request-struct form, full control; `Convert*` =
one-input convenience.*

---

## 4. Design improvements (new surface, zero breakage)

| # | Gap | Proposal |
|---|-----|----------|
| D1 | **Async API entirely missing** (`/v1/convert/*/async`, `/v1/status/poll/{id}`, `/v1/result/{id}`) — README admits it. This is the endpoint class you want for GPU queues and big PDFs, and it is why the 5-min client timeout exists. | `ConvertFileAsync`, `ConvertSourceAsync`, `ChunkHybridFileAsync`, `TaskStatus(ctx,id)`, `TaskResult(ctx,id)`, and `WaitTask(ctx, id, WithPollInterval(d))` using the spec's `wait` long-poll param. CLI: `--async [--wait]`, printing `task_id` on submit. |
| D2 | `ZipTarget`/PUT/S3 targets unusable (B2, B3) | Blob-aware API: `ProcessURLTo(ctx, req, w io.Writer) (*TargetSummary, error)` and/or `OpenURL(ctx, req) (io.ReadCloser, string, error)`. Existing `ProcessURL` keeps its signature. |
| D3 | No multi-document CLI | `docli convert a.pdf b.pdf -o out/`, `docli chunk urls.txt`; change `ExactArgs(1)` → `MinimumNArgs(1)` (purely additive), plus `--concurrency N`. Big real-world win for batch RAG prep. |
| D4 | `ChunkResponse.Documents` is `[]json.RawMessage` and `IncludeConvertedDoc` has no CLI flag | Type `ExportResult` (it wraps the `Document` type you already have) and expose `--include-converted-doc`. |
| D5 | `chunk` never caches | Reuse `FileCache` with a chunk-aware key (chunker + chunking options). Flag `--cache` (default off = today's behavior), so no surprise for existing users. |
| D6 | `/v1/memory/stats`, `/v1/memory/counts`, `/v1/clear/converters`, `/v1/clear/results` unwrapped | Trivial additions behind `docli memory`/`docli clear` (they are for the in-memory backend; gate help text accordingly). |
| D7 | Cache correctness | (a) **URL sources have no TTL** — a changed document at the same URL is stale forever; add `--max-age` (default `0` = current behavior) and/or store the URL's `ETag`/`Last-Modified`. (b) Key ignores the **server base URL**, so two servers reporting identical `/version` share entries — include the host in the namespace and add an explicit `keyVersion = "v1"` constant so future key changes bump cleanly instead of silently aliasing. (c) Write `server_version.json` atomically (temp+rename; currently `os.WriteFile`, torn reads on concurrent CLI runs). (d) Stamp entries with `{client_version, server_url, created_at}` for `docli cache ls`. (e) `docli cache prune --older-than 30d --max-mb N`. (f) `MkdirAll` 0700 for the root (entries are already 0600 via `CreateTemp`, so this is only about leaking the namespace listing). |
| D8 | `ServerVersion` is racy for library users (0% coverage) | Guard with `sync.Mutex`/`singleflight`; return the write error instead of dropping it (`cache.go:222`). |
| D9 | Multi-server ergonomics | `~/.config/docli/config.yaml` with named endpoints (`--server prod`), XDG config spec, env-var override order documented. Purely additive; today's `-s <url>` keeps working verbatim. |
| D10 | Testability of the library | Document the mock recipe (users cannot fake a concrete `*Client`), or add `type API interface { … }` implemented by `*Client`. Keep `File`/`Cache` interfaces as the model — those are already the good pattern. |
| D11 | Zero observability | `WithLogger(*slog.Logger)` (stdlib, no dep) + `WithRoundTripper` (C3). Log one structured line per request: path, status, duration, bytes, server version hash. |
| D12 | Long conversions look hung | When stderr is a TTY, print "converting… (task queued at position N)"; keep stderr byte-clean when not a TTY (`--quiet` to force silence). |

---

## 5. CLI-specific items

1. **Route all diagnostics through `cmd.ErrOrStderr()`** (currently 5 hardcoded
   `os.Stderr` writes in `main.go`). This is *the* blocker for CLI e2e tests and
   is why coverage sits at 27%. Combined with `cmd.SetOut`/`SetErr`/`SetArgs`,
   you can test `convert`/`chunk` end-to-end against `httptest` — the
   highest-value test work in the repo.
2. **`--timeout`** global flag (default 5m to preserve behavior) +
   `DOCLING_TIMEOUT`. Users converting a 400-page PDF have no escape hatch today
   short of writing Go.
3. **Exit-code contract.** Everything is `exit 1`. Document it, and consider
   *additive* distinctions later (`2` usage, `3` server unreachable, `4`
   conversion failed) — behind a flag or announced as a v0.1.x change, since
   scripts may depend on it.
4. **`--server` normalization/feedback.** `docli -s localhost:5001 health` fails
   with `unsupported protocol scheme ""`. Prepend `http://` when the scheme is
   missing, and include the resolved URL in errors
   (`docli: GET http://localhost:5001/health: …`). Consider a hidden
   `--print-request`/`--dry-run` that dumps the JSON body — invaluable when a
   422 is ambiguous.
5. **`--to` dedupe:** `--to md,md` currently writes the same file twice; also
   sanity-check `--from`/`--to` overlap.
6. **`chunk`:** warn (stderr) when `len(resp.Chunks) == 0` instead of exiting 0
   with empty stdout; add `--include-converted-doc` (D4); `--pretty` currently
   emits nested `documents` un-indented.
7. **`--output` + `--to` interplay:** when `--output` is set and a format is
   missing, the error should name the file that *was* written before the failure
   (paired with the B8 atomicity fix).
8. **`--ocr-lang` vs `--from` inconsistency:** the former is `StringVar` +
   `splitComma`, the latter `StringSliceVar` (CSV semantics — quotes/backslashes
   are live). Standardize on `StringArrayVar` + your own splitter for all list
   flags, so `--from 'pdf,docx'` and `--ocr-lang 'en,de'` behave identically.
   (Values containing commas are currently impossible to express.)

---

## 6. Tests, CI, repo hygiene

**Test gaps (measured):** `ServerVersion`, `readCachedVersion`,
`writeCachedVersion` **0%** (the entire "cache namespace" feature is untested);
`ConvertPath`, `EncodeFile`, `ChunkHierarchicalFile`, `ChunkHybridPath`,
`ChunkHierarchicalPath` **0%**; no CLI command-level test at all; no
goroutine-leak test; no test that the `--status` stderr contract is stable; no
test asserting the multipart field names against the spec (`convert_do_ocr`,
`chunking_max_tokens`, …) — that mapping is the most breakable thing in the repo
and deserves a golden test generated from `openapi.json`.

Worth adding: `TestMultipartFieldNamesMatchSpec` (parse `openapi.json`, compare
against `encodeFormFields` output). It converts "spec drift" from a runtime
surprise into a CI failure.

**CI is absent** — there is no `.github/`, yet deb/rpm are published. Add:

- `ci.yaml`: `gofmt -l`, `go vet`, `go build`, `go test -race -cover`,
  `staticcheck`, `govulncheck`, matrix `1.24.x`/`1.25.x`, `windows/macos` build
  (nothing here is Unix-specific except `syscall.SIGTERM` — worth a compile
  check).
- `release.yaml` on tag: build + `nfpm package` for deb/rpm + checksums + SBOM,
  replacing manual uploads (the Makefile targets exist; only the trigger is
  missing).
- `dependabot.yml` for `gomod` + `github-actions`.
- Coverage floor + badge; `SECURITY.md`.

**Module payload.** `go install`/`go get` ships every tracked file:
`notes/sdk-golang-oss-comparison-go{,-abridged}.txt` (156 KB), `static/*.jpeg`
(576 KB), `openapi.json` (190 KB) ≈ **0.9 MB of non-code in every download of a
2,600-LOC library.** Keep `openapi.json` (spec of record) but drop the
abridged/duplicate `.txt` notes to the wiki or `docs/`, and keep only the `-s.jpeg`
thumbnail. Also record provenance for the snapshot (`docling-serve vX.Y.Z`,
fetched `<date>`) and add `make openapi` to re-fetch it — right now there is no
way to tell which server version this client was written against, which matters
a lot for a hand-written client.

**Docs.** Add `doc.go` + `Example()` functions (`ExampleClient_ConvertURL`,
`ExampleConvertResponse_Err`) so pkg.go.dev shows runnable snippets; add
`CHANGELOG.md` (v0.1.3→v0.1.6 already had breaking-ish API reworks — `46b9de6
"rework api"`); state the compatibility policy explicitly (v0 → semver-ish: API
changes only in minors, noted in CHANGELOG). Fix CONTRIBUTING tyops
("contribue", "Asmaller").

---

## 7. Suggested execution order

| PR | Contents | Risk |
|----|----------|------|
| 1 | B1 leak fix + regression test; B5 limited/rune-safe error bodies; B9 nil-guard; C12 error-prefix unify | none (internal) |
| 2 | B2/B5/B6/C2/B10: response dispatch + `APIError` fields + `UnexpectedResponseError` + filename sanitization + strict page-range validation | only affects paths that were already broken |
| 3 | B4 no negative caching; D7a/c/f cache TTL, atomic version file, 0700, `keyVersion` | one-time cache misses |
| 4 | C1 `--status`/stderr via `ErrOrStderr` + CLI e2e tests + `--timeout` | none |
| 5 | C3 `WithRoundTripper` → C4 `WithRetries` → D11 `WithLogger` | additive |
| 6 | C8 `Timings`/`Extra` + C9 `ConvertOptions.Extra` + CLI `--profile` | additive |
| 7 | CI, dependabot, release workflow, module slimming, spec provenance + `TestMultipartFieldNamesMatchSpec` | none |
| 8 | D1 async + `WaitTask` + `docli --async`; D2 blob targets; D3 batch inputs; D4/D5 chunk | additive |

**Deliberately avoided** (breaking, not worth it): renaming
`Process*`/`Convert*`; making `Client` fields private; switching
`Document.Contents` to a struct; changing the default `--image-export-mode`;
changing exit codes; changing the cache key layout without a versioned
namespace.
