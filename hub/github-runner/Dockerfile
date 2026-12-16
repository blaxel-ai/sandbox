ARG SANDBOX_VERSION=latest
FROM ghcr.io/blaxel-ai/sandbox:${SANDBOX_VERSION} AS sandbox-api

FROM ubuntu:24.04

ARG RUNNER_VERSION=2.338.2
ARG RUNNER_SHA256=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
ARG DEBIAN_FRONTEND=noninteractive

ENV DOCKER_INSECURE_NO_IPTABLES_RAW=1

RUN apt-get update -qq \
  && apt-get install -y -qq --no-install-recommends \
    build-essential \
    ca-certificates \
    curl \
    docker-buildx \
    docker-compose-v2 \
    docker.io \
    git \
    git-lfs \
    gnupg \
    iproute2 \
    iptables \
    jq \
    lsb-release \
    netcat-openbsd \
    python3 \
    python3-pip \
    python3-venv \
    shellcheck \
    sudo \
    unzip \
    wget \
    xz-utils \
    zip \
    zstd \
  && rm -rf /var/lib/apt/lists/* \
  && command -v nc wget shellcheck >/dev/null

RUN update-alternatives --set iptables /usr/sbin/iptables-legacy \
  && update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy

RUN mkdir -p /actions-runner \
  && curl -fsSL --retry 3 --retry-delay 5 -o /tmp/actions-runner.tar.gz \
    "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz" \
  && echo "${RUNNER_SHA256}  /tmp/actions-runner.tar.gz" | sha256sum -c - \
  && tar xzf /tmp/actions-runner.tar.gz -C /actions-runner \
  && rm /tmp/actions-runner.tar.gz \
  && /actions-runner/bin/installdependencies.sh \
  && rm -rf /var/lib/apt/lists/*

ARG GO_TOOLCHAINS="1.27.4:7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840 1.27.3:65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40 1.26.11:9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec 1.26.0:aac1b08a0fb0c4e0a7c1555beb7b59180b05dfc5a3d62e40e9de90cd42f88235"
ARG NODE_TOOLCHAINS="24.22.3:4f2b175a6d53a5c617a80dba2676238a0688cef28c6da4eba35c7d844e66fcfb 22.23.5:cdeb8670a0c81f51b4dc4ac61919f9b1ad917b304bf8221eb939570663d240f8"

RUN set -e; \
  install_tool() { \
    tool=$1 version=$2 sum=$3 url=$4; \
    curl -fsSL --retry 3 --retry-delay 5 -o /tmp/tool.tar "$url"; \
    echo "$sum  /tmp/tool.tar" | sha256sum -c -; \
    mkdir -p "/opt/toolcache/$tool/$version/x64"; \
    tar xf /tmp/tool.tar -C "/opt/toolcache/$tool/$version/x64" --strip-components=1; \
    touch "/opt/toolcache/$tool/$version/x64.complete"; \
    rm /tmp/tool.tar; \
  }; \
  for toolchain in $GO_TOOLCHAINS; do \
    version=${toolchain%%:*}; \
    install_tool go "$version" "${toolchain#*:}" "https://go.dev/dl/go${version}.linux-amd64.tar.gz"; \
  done; \
  for toolchain in $NODE_TOOLCHAINS; do \
    version=${toolchain%%:*}; \
    install_tool node "$version" "${toolchain#*:}" "https://nodejs.org/dist/v${version}/node-v${version}-linux-x64.tar.xz"; \
  done

COPY --from=sandbox-api /sandbox-api /usr/local/bin/sandbox-api

COPY hub/github-runner/entrypoint.sh /entrypoint.sh
COPY hub/github-runner/start-runner.sh /usr/local/bin/start-runner
COPY hub/github-runner/job-started.sh /usr/local/bin/job-started.sh
COPY hub/github-runner/clear-binfmt-misc.sh /usr/local/bin/clear-binfmt-misc
COPY hub/github-runner/stop-job-processes.sh /usr/local/bin/stop-job-processes
COPY hub/github-runner/mount-work.sh /usr/local/bin/mount-work
RUN chmod +x /entrypoint.sh /usr/local/bin/start-runner /usr/local/bin/job-started.sh /usr/local/bin/clear-binfmt-misc /usr/local/bin/stop-job-processes /usr/local/bin/mount-work

ENTRYPOINT ["/entrypoint.sh"]
