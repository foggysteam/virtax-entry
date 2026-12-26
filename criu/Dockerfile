# CRIU from its own source at a fixed commit, plus the patches in this folder. GPL-2.0-only, like CRIU.
FROM ubuntu:26.04 AS build
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends git ca-certificates build-essential pkg-config \
    libprotobuf-dev libprotobuf-c-dev protobuf-c-compiler protobuf-compiler python3-protobuf libcap-dev libnl-3-dev libnl-route-3-dev libnet1-dev \
    libnftables-dev libgnutls28-dev uuid-dev libbsd-dev libaio-dev >/dev/null
RUN git clone -q --depth 1 -b v4.3.1 https://github.com/checkpoint-restore/criu.git /criu && [ "$(git -C /criu rev-parse HEAD)" = 3ce556b7e8291c1bfdca974962f6282d7802b69f ]
COPY *.patch /patches/
RUN cd /criu && git apply --verbose /patches/*.patch && { make -j6 criu >log 2>&1 || { grep -m5 "error:" log; exit 1; }; } && strip criu/criu && criu/criu --version
FROM scratch
COPY --from=build /criu/criu/criu /
