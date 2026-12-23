# Unpaced loopback benchmark

On 2026-12-23 at 11:15 UTC we ran Go 1.27.4 on Apple M1, darwin/arm64, with eight logical CPUs and `GOMAXPROCS=8`. The client and server shared one process. Other machine activity was uncontrolled.

```sh
go test -run '^$' -bench '^BenchmarkLoopbackCapacity$' -benchtime=10000x -count=3 -cpu=8 ./cmd/collector
```

Each worker requests another page as soon as it finishes decoding the last one. Each HTTP/1.1 response contains the same 2,254 bytes of synthetic KICK v2 JSON. The benchmark calls the collector's `kickPage` and requires 12 decoded records per request and an exact count of server hits. The timer includes connection establishment and worker startup. Fixture setup and teardown are excluded.

All 180,000 measured requests passed. Each cell reports whole requests per second across all workers for a 10,000-request run or the median of three runs.

| Workers | Run 1 | Run 2 | Run 3 | Median |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 3,356 | 3,047 | 5,146 | 3,356 |
| 4 | 9,878 | 11,607 | 18,500 | 11,607 |
| 8 | 21,990 | 27,440 | 27,565 | 27,440 |
| 16 | 19,826 | 10,769 | 11,971 | 11,971 |
| 32 | 9,685 | 8,407 | 10,171 | 9,685 |
| 64 | 10,356 | 17,134 | 11,604 | 11,604 |

The fastest runs lasted under half a second. The spread limits conclusions about optimal concurrency or sustainable throughput. Public networks, TLS, credentials, provider quotas, persistence and browser rendering are outside this benchmark. See the [20-second paced run](loopback.json) for latency at a fixed target.
