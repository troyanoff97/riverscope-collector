FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /collector ./cmd/collector

# Local Compose already has its own Python engine and optional LLM.
FROM scratch AS collector
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /collector /collector
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/collector"]
CMD ["serve"]

FROM golang:1.27-bookworm AS artifacts
WORKDIR /assets
RUN curl -fsSL --retry 3 -o qwen.gguf \
      https://huggingface.co/bartowski/Qwen2.5-0.5B-Instruct-GGUF/resolve/41ba88dbac95fed2528c92514c131d73eb5a174b/Qwen2.5-0.5B-Instruct-Q3_K_S.gguf && \
    echo '468787b643ef9081a75c6e7bd98da987f46583250248e0a0a7aca173308e8d34  qwen.gguf' | sha256sum -c -
ARG TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) cpu=x64; digest=38bfe6d8a6bd08f954b5b823269228d437b2a45d6aacc37ebde9e029a805bbd1 ;; \
      arm64) cpu=arm64; digest=b854ca19479c40fffeb38982ed8d16839db81d61aae363cb8a495e431cf4bcee ;; \
      *) exit 1 ;; esac && \
    curl -fsSL --retry 3 -o bin.tgz \
      "https://github.com/ggml-org/llama.cpp/releases/download/b13649/llama-b13649-bin-ubuntu-$cpu.tar.gz" && \
    echo "$digest  bin.tgz" | sha256sum -c - && mkdir llama && \
    tar xzf bin.tgz -C llama --strip-components=1 && \
    find llama -type f ! -name 'lib*.so*' ! -name 'LICENSE*' ! -name llama-server -delete
RUN apt-get update && apt-get install -y --no-install-recommends bzip2 && rm -rf /var/lib/apt/lists/* && \
    model=sherpa-onnx-streaming-zipformer-en-20M-2023-02-17 && \
    curl -fsSL --retry 3 -o model.tar.bz2 \
      "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/$model.tar.bz2" && \
    echo '9c559283e8498d3fe95913c79ca1cb454bb26281ac2b102b41306c7d752765d9  model.tar.bz2' | sha256sum -c - && \
    mkdir radio && tar xjf model.tar.bz2 -C radio --strip-components=1 \
      "$model/tokens.txt" "$model/encoder-epoch-99-avg-1.int8.onnx" \
      "$model/decoder-epoch-99-avg-1.int8.onnx" "$model/joiner-epoch-99-avg-1.int8.onnx" && \
    rm model.tar.bz2
RUN curl -fsSL --retry 3 -o engine.tgz \
      https://codeload.github.com/troyanoff97/riverscope-engine/tar.gz/e85ef6393612a3bfdf0ab707bf8d80f63120b7e4 && \
    echo '97c29c46b8e7fdc12210b10cb4eb26ed0c6d8a4b6dfd31cc474567bc7fc6ab3f  engine.tgz' | sha256sum -c - && \
    mkdir engine && tar xzf engine.tgz -C engine --strip-components=1

FROM python:3.12-slim-bookworm AS hosted
RUN apt-get update && apt-get install -y --no-install-recommends libgomp1 libstdc++6 && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=artifacts /assets/engine/requirements-hosted.txt ./
RUN pip install --no-cache-dir --disable-pip-version-check -r requirements-hosted.txt
COPY --from=artifacts /assets/llama /opt/llama/
COPY --from=artifacts /assets/qwen.gguf /opt/qwen.gguf
COPY --from=artifacts /assets/radio /opt/radio/
COPY --from=artifacts /assets/engine/riverscope /app/riverscope/
COPY --from=artifacts /assets/engine/web/data /app/web/data/
COPY --from=build /collector /collector
COPY start.sh ./
ENV PYTHONDONTWRITEBYTECODE=1 MALLOC_ARENA_MAX=2
ENV RIVERSCOPE_RADIO_MODEL=/opt/radio OPENBLAS_NUM_THREADS=1 OMP_NUM_THREADS=1
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/bin/bash", "/app/start.sh"]
CMD ["serve"]
