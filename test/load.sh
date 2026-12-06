#!/bin/sh
# load.sh — bounded load test against the shipped image.
#
# It does not build the image: it starts `<slug>:test` (what ./build.sh
# produces) with a generated Caddyfile and document root, publishes the port on
# the host, then drives concurrent load from a stdlib-only Go generator run in
# the builder container. No host Go toolchain is used, and the generator needs
# no network (no module downloads).
#
# Scenarios: a cached read (LRU hit path) and a batched write (one transaction
# per batch). Tune with DURATION and WORKERS in the environment.
#
#   DURATION=5 WORKERS=50 ./test/load.sh
#
# Requires a Linux host: the load container uses --network host to reach the
# published port on 127.0.0.1.
set -eu

TMP=$(mktemp -d /tmp/caddy-load-XXXXXX)
PORT="${LOAD_PORT:-9097}"
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${LOAD_IMAGE:-${SLUG}:test}"
BUILDER="${LOAD_BUILDER:-caddy:2.11.9-builder-alpine}"
CONTAINER_NAME="caddysqlite-load-runner"
DURATION="${DURATION:-5}"
WORKERS="${WORKERS:-50}"

cleanup() {
	docker rm -f "$CONTAINER_NAME" 2>/dev/null || true
	rm -rf "$TMP"
}
trap cleanup EXIT

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
	echo "image $IMAGE not found; run ./build.sh first" >&2
	exit 1
fi

# ── Fixtures: one database, one schema, 100 seed rows ────
mkdir -p "$TMP/migrations" "$TMP/load"

cat > "$TMP/migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS items (
    id    INTEGER PRIMARY KEY AUTOINCREMENT,
    label TEXT
);
WITH RECURSIVE seq(n) AS (
    SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100
)
INSERT INTO items (label) SELECT 'row-' || n FROM seq;
SQL

cat > "$TMP/Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		batch_size    128
		batch_timeout 1ms
		cache_ttl     60s
		cache_max     1000
		timeout       30s

		database load {
			attach load /data/load.db {
				migrate /data/migrations
			}
		}
	}
}

:80 {
	# Cached single-row read: a tiny response so the LRU hit path, not JSON
	# encoding of a large result set, is what the throughput measures.
	route /read {
		sqlite {
			database load
			query  "SELECT id, label FROM load.items WHERE id = 1"
			output json
		}
	}

	# Batched write: concurrent POSTs coalesce into one transaction per batch.
	route /write {
		sqlite {
			database load
			query  "INSERT INTO load.items (label) VALUES (json_extract(?, '$.label'))"
			bind   1 {http.request.body}
			output none
			status 204
		}
	}

	route /health {
		sqlite {
			database load
			query  "SELECT 'ok' AS health"
			output json
		}
	}
}
CADDY

# ── Load generator: stdlib only, no module downloads ─────
mkdir -p "$TMP/load"
cat > "$TMP/load/go.mod" << 'MOD'
module caddysqlite-load

go 1.21
MOD

cat > "$TMP/load/main.go" << 'GO'
package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func main() {
	target := os.Getenv("LOAD_URL")
	if target == "" {
		fmt.Fprintln(os.Stderr, "LOAD_URL is required")
		os.Exit(2)
	}
	workers := envInt("LOAD_WORKERS", 50)
	dur := time.Duration(envInt("LOAD_DURATION", 5)) * time.Second
	warmup := time.Duration(envInt("LOAD_WARMUP", 1)) * time.Second
	trials := envInt("LOAD_TRIALS", 3)
	method := os.Getenv("LOAD_METHOD")
	if method == "" {
		method = "GET"
	}
	body := []byte(os.Getenv("LOAD_BODY"))

	tr := &http.Transport{
		MaxIdleConns:        workers,
		MaxIdleConnsPerHost: workers,
	}
	client := &http.Client{Transport: tr, Timeout: 20 * time.Second}

	// runOnce drives workers for one window and returns ok, fail and per-worker
	// latencies. The caller decides whether the window counts.
	runOnce := func(d time.Duration) (int64, int64, [][]time.Duration) {
		var ok, fail int64
		lat := make([][]time.Duration, workers)
		deadline := time.Now().Add(d)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for time.Now().Before(deadline) {
					var rdr io.Reader
					if len(body) > 0 {
						rdr = bytes.NewReader(body)
					}
					req, err := http.NewRequest(method, target, rdr)
					if err != nil {
						atomic.AddInt64(&fail, 1)
						continue
					}
					if len(body) > 0 {
						req.Header.Set("Content-Type", "application/json")
					}
					t0 := time.Now()
					resp, err := client.Do(req)
					if err != nil {
						atomic.AddInt64(&fail, 1)
						continue
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					lat[w] = append(lat[w], time.Since(t0))
					if resp.StatusCode >= 200 && resp.StatusCode < 300 {
						atomic.AddInt64(&ok, 1)
					} else {
						atomic.AddInt64(&fail, 1)
					}
				}
			}(w)
		}
		wg.Wait()
		return ok, fail, lat
	}

	// Warm up connections and the cache so the first measured trial is not
	// skewed by cold-start setup. The result is discarded.
	if warmup > 0 {
		runOnce(warmup)
	}

	// Measure several back-to-back trials and report the median throughput, so
	// a single noisy window (host CPU, thermal) does not decide the number.
	rates := make([]float64, 0, trials)
	all := make([]time.Duration, 0, workers*trials*64)
	var totalOK, totalFail int64
	for t := 0; t < trials; t++ {
		start := time.Now()
		ok, fail, lat := runOnce(dur)
		elapsed := time.Since(start)
		totalOK += ok
		totalFail += fail
		if elapsed > 0 {
			rates = append(rates, float64(ok)/elapsed.Seconds())
		}
		for _, s := range lat {
			all = append(all, s...)
		}
	}

	sort.Float64s(rates)
	median := 0.0
	if len(rates) > 0 {
		median = rates[len(rates)/2]
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	pct := func(p float64) string {
		if len(all) == 0 {
			return "-"
		}
		i := int(p * float64(len(all)-1))
		return fmt.Sprintf("%.2fms", float64(all[i].Microseconds())/1000.0)
	}

	total := totalOK + totalFail
	errPct := 0.0
	if total > 0 {
		errPct = 100 * float64(totalFail) / float64(total)
	}
	fmt.Printf("  target=%s method=%s workers=%d duration=%s trials=%d warmup=%s\n", target, method, workers, dur, trials, warmup)
	fmt.Printf("  requests=%d ok=%d fail=%d (%.1f%% errors)\n", total, totalOK, totalFail, errPct)
	fmt.Printf("  throughput median=%.0f req/s (min=%.0f max=%.0f) across %d trials\n", median, rates[0], rates[len(rates)-1], len(rates))
	fmt.Printf("  latency p50=%s p90=%s p95=%s p99=%s\n", pct(0.50), pct(0.90), pct(0.95), pct(0.99))
	if totalOK == 0 {
		os.Exit(1)
	}
}
GO

echo "=== Starting Caddy container ($IMAGE) ==="
docker run -d \
	--name "$CONTAINER_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile:ro" \
	-v "$TMP:/data" \
	-p "$PORT:80" \
	"$IMAGE" \
	run --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null

echo "=== Waiting for Caddy ==="
READY=0
for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then
		READY=1
		echo "Caddy ready after ${i}s"
		break
	fi
	sleep 1
done
if [ "$READY" -ne 1 ]; then
	echo "Caddy did not become ready" >&2
	docker logs "$CONTAINER_NAME" 2>&1 | tail -20 | sed 's/^/  /' >&2
	exit 1
fi

run_load() {
	_url="$1"
	_method="$2"
	_body="$3"
	timeout 180 docker run --rm --network host \
		-v "$TMP/load:/work" \
		-v caddy-sf-mod:/mod \
		-e GOMODCACHE=/mod \
		-e GOCACHE=/mod/gocache \
		-e CGO_ENABLED=0 \
		-e LOAD_URL="$_url" \
		-e LOAD_METHOD="$_method" \
		-e LOAD_BODY="$_body" \
		-e LOAD_DURATION="$DURATION" \
		-e LOAD_WORKERS="$WORKERS" \
		-e LOAD_TRIALS="${LOAD_TRIALS:-3}" \
		-e LOAD_WARMUP="${LOAD_WARMUP:-1}" \
		-e GOMAXPROCS="${LOAD_GOMAXPROCS:-4}" \
		-w /work "$BUILDER" \
		go run .
}

echo ""
echo "=== Scenario 1: cached read (GET /read) ==="
run_load "http://127.0.0.1:$PORT/read" "GET" ""

echo ""
echo "=== Scenario 2: batched write (POST /write) ==="
run_load "http://127.0.0.1:$PORT/write" "POST" '{"label":"load"}'

echo ""
echo "=== Done ==="