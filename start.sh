#!/bin/bash
set -euo pipefail
if [[ ${1:-serve} != serve || ${RIVERSCOPE_RAG:-1} == 0 ]]; then
    exec /collector "$@"
fi

# Keep the API and inference in one failure domain. Only Go receives provider keys.
children=()
shutdown() {
    trap - EXIT INT TERM
    if (( ${#children[@]} )); then
        kill -TERM "${children[@]}" 2>/dev/null || true
        wait || true
    fi
}
trap shutdown EXIT
trap 'exit 0' INT TERM

env -i PATH="$PATH" LD_LIBRARY_PATH=/opt/llama OMP_NUM_THREADS=1 \
    /opt/llama/llama-server -m /opt/qwen.gguf --alias local --host 127.0.0.1 --port 18081 \
    -c 1536 -np 1 -t 1 -b 64 -ub 32 --threads-http 2 --no-repack --no-ui --cache-ram 0 \
    -ngl 0 --fit off --log-disable &
children+=("$!")
# Do not expose a healthy public port before the model has even loaded.
for attempt in {1..90}; do
    kill -0 "${children[0]}"
    if (exec 3<>/dev/tcp/127.0.0.1/18081
        printf 'GET /health HTTP/1.0\r\nHost: localhost\r\n\r\n' >&3
        read -r -t 2 line <&3 && [[ $line == *' 200 '* ]]) 2>/dev/null; then
        break
    fi
    if (( attempt == 90 )); then echo 'Model failed readiness check' >&2; exit 1; fi
    sleep 1
done
export RIVERSCOPE_RAG=1 PORT=${PORT:-8080}
/collector "$@" &
children+=("$!")
unset KICK_CLIENT_ID KICK_CLIENT_SECRET YOUTUBE_API_KEY TWITCH_CLIENT_ID TWITCH_CLIENT_SECRET
export LOCAL_LLM_URL=http://127.0.0.1:18081/v1 RIVERSCOPE_COLLECTOR=local
python -m uvicorn riverscope.hosted:app --host 127.0.0.1 --port 18082 --no-access-log &
children+=("$!")
wait -n
echo 'A required service exited' >&2
exit 1
