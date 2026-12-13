# syntax=docker/dockerfile:1.7
# Multi-stage hardened container for numan isolated C++ Vision Worker
# Zero PostgreSQL / MongoDB / Redis / JWT / Legal Vault dependencies.

FROM debian:bookworm-slim AS builder

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    git \
    pkg-config \
    ca-certificates \
    libopencv-dev \
    libssl-dev \
    libcurl4-openssl-dev \
    nlohmann-json3-dev \
    libhttplib-dev \
    libopenblas-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /deps

# Meta ThreatExchange PDQ reference C++ implementation (header/source)
RUN git clone --depth 1 https://github.com/facebook/ThreatExchange.git /deps/ThreatExchange

# Optional Faiss CPU binary index build (Hamming IndexBinaryFlat / IndexBinaryIVF)
ARG BUILD_FAISS=ON
RUN if [ "$BUILD_FAISS" = "ON" ]; then \
      git clone --depth 1 --branch v1.8.0 https://github.com/facebookresearch/faiss.git /deps/faiss && \
      cmake -S /deps/faiss -B /deps/faiss/build \
        -DFAISS_ENABLE_GPU=OFF \
        -DFAISS_ENABLE_PYTHON=OFF \
        -DBUILD_TESTING=OFF \
        -DCMAKE_BUILD_TYPE=Release && \
      cmake --build /deps/faiss/build -j"$(nproc)" && \
      cmake --install /deps/faiss/build; \
    fi

WORKDIR /src
COPY . /src

RUN cmake -S /src -B /src/build \
      -DCMAKE_BUILD_TYPE=Release \
      -DNUMAN_WITH_OPENCV=ON \
      -DNUMAN_WITH_FAISS="${BUILD_FAISS}" \
      -DNUMAN_WITH_META_PDQ=ON \
      -DCMAKE_CXX_FLAGS="-I/deps/ThreatExchange/pdq/cpp" && \
    cmake --build /src/build -j"$(nproc)" && \
    ctest --test-dir /src/build --output-on-failure

FROM debian:bookworm-slim AS runtime

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libopencv-core406 \
    libopencv-imgproc406 \
    libopencv-imgcodecs406 \
    libopencv-features2d406 \
    libopencv-calib3d406 \
    libssl3 \
    libcurl4 \
    libopenblas0 \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 vision \
    && useradd -u 10001 -g 10001 -s /usr/sbin/nologin -m vision \
    && mkdir -p /var/lib/numan-vision \
    && chown -R 10001:10001 /var/lib/numan-vision

COPY --from=builder /src/build/vision-worker /usr/local/bin/vision-worker

USER 10001:10001
WORKDIR /var/lib/numan-vision

ENV PORT=8090 \
    NVME_INDEX_DIR=/var/lib/numan-vision \
    VISION_INDEX_BACKEND=faiss \
    VISION_ORB_MAX_KEYPOINTS=1000

EXPOSE 8090

ENTRYPOINT ["/usr/local/bin/vision-worker"]
