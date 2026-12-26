# Builds both programs into out/:  docker build -o out .
FROM golang:1-alpine AS transplant
WORKDIR /src
COPY go.mod go.sum main.go ./
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /transplant .

# CRIU from its own source at a fixed commit, plus the patches in criu/. GPL-2.0-only, see criu/COPYING. transplant only runs it.
# It is linked statically, because it has to run on whatever the host is and in the machine.
FROM ubuntu:26.04 AS criu
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends git ca-certificates build-essential pkg-config \
    libprotobuf-dev libprotobuf-c-dev protobuf-c-compiler protobuf-compiler python3-protobuf libcap-dev libnl-3-dev libnl-route-3-dev libnet1-dev uuid-dev libbsd-dev >/dev/null
RUN git clone -q --depth 1 -b v4.3.1 https://github.com/checkpoint-restore/criu.git /criu && [ "$(git -C /criu rev-parse HEAD)" = 3ce556b7e8291c1bfdca974962f6282d7802b69f ]
COPY criu/*.patch /patches/
# GMONLDOPT is for the last link only. LDFLAGS would also reach the code that CRIU puts into other programs.
RUN cd /criu && git apply /patches/*.patch && { make -j"$(nproc)" criu GMONLDOPT=-static >log 2>&1 || { grep -m5 "error:" log; exit 1; }; } && strip criu/criu && criu/criu --version

FROM scratch
COPY --from=transplant /transplant /
COPY --from=criu /criu/criu/criu /
