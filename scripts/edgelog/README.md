# The edge's log lines

The root helper adds two fixed parts to the edge's config so that its log says what failed and leaves out who asked (agent-protocol v1.42, `internal/agent/edge/logparts.go`). Which fields Caddy writes can change with its version, so this test runs the real Caddy with the real parts and reads every line.

```bash
cd scripts/edgelog && go test -count=1 -v ./...
```

It takes ports 80 and 443 on the machine (run it as root, or in a container), downloads and builds Caddy, and needs about a minute. It is a module of its own, so nothing here becomes a dependency of the agent or the helper, and `go test ./...` from the repo root does not run it.

**Run it before** the edge's image moves (`PinnedImage` and `PinnedCaddy` in `internal/agent/edge/edge.go`) and before a change to the two parts. Set the Caddy version in this `go.mod` to the image's first (`go get github.com/caddyserver/caddy/v2@vX.Y.Z && go mod tidy`); `TestEdgeLogTestUsesPinnedCaddy` in the change gates fails while the two differ. Paste the result into the pull request.
