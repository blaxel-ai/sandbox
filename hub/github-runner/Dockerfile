ARG SANDBOX_VERSION=latest
FROM ghcr.io/blaxel-ai/sandbox:${SANDBOX_VERSION} AS sandbox-api

FROM ubuntu:24.04

ARG RUNNER_VERSION=2.338.2
ARG RUNNER_SHA256=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
ARG DEBIAN_FRONTEND=noninteractive

ENV DOCKER_INSECURE_NO_IPTABLES_RAW=1

# The command-line tools of GitHub's ubuntu-latest image (actions/runner-images,
# Ubuntu 24.04), so workflows that call them in run steps work unchanged.
# Language toolchains beyond the default ones are left to the setup-* actions.
# The hosted image is a full Ubuntu install, so it also has system tools that
# the ubuntu:24.04 base lacks and its package list does not name (lsof, ps,
# fuser, less, bc, strace): those are listed here too. Its resolver also answers
# localhost and every *.localhost name with loopback (RFC 6761); myhostname
# in nsswitch does the same here, which tests of loopback guards rely on. The
# sandbox platform rewrites nsswitch.conf when it creates a sandbox, so
# start-runner adds myhostname back (localhost-names.sh) before each job.
RUN apt-get update -qq \
  && apt-get install -y -qq --no-install-recommends \
    acl \
    amazon-ecr-credential-helper \
    ansible \
    aria2 \
    autoconf \
    automake \
    bc \
    bison \
    brotli \
    build-essential \
    buildah \
    bzip2 \
    ca-certificates \
    cmake \
    curl \
    dnsutils \
    docker-buildx \
    docker-compose-v2 \
    docker.io \
    dpkg-dev \
    fakeroot \
    file \
    flex \
    ftp \
    git \
    git-ftp \
    git-lfs \
    gnupg \
    haveged \
    iproute2 \
    iptables \
    iputils-ping \
    jq \
    less \
    libicu-dev \
    libnss-myhostname \
    libnss3-tools \
    libsqlite3-dev \
    libssl-dev \
    libtool \
    libyaml-dev \
    locales \
    lsb-release \
    lsof \
    lz4 \
    m4 \
    mediainfo \
    mercurial \
    net-tools \
    netcat-openbsd \
    ninja-build \
    openssh-client \
    p7zip-full \
    parallel \
    patchelf \
    pigz \
    pipx \
    pkg-config \
    podman \
    procps \
    psmisc \
    python-is-python3 \
    python3 \
    python3-pip \
    python3-venv \
    rpm \
    rsync \
    shellcheck \
    skopeo \
    sqlite3 \
    sshpass \
    strace \
    sudo \
    swig \
    telnet \
    texinfo \
    time \
    tree \
    tzdata \
    unzip \
    upx-ucl \
    wget \
    xvfb \
    xz-utils \
    yamllint \
    zip \
    zstd \
    zsync \
  && rm -rf /var/lib/apt/lists/* \
  && command -v 7z aria2c bc cmake dig docker-credential-ecr-login fuser git-ftp less lsof mediainfo nc ninja podman ps rsync shellcheck sqlite3 strace wget yamllint >/dev/null \
  && (grep -Eq "^hosts:.*\bmyhostname\b" /etc/nsswitch.conf || sed -i -E "s/^(hosts:[[:space:]]+files)/\1 myhostname/" /etc/nsswitch.conf) \
  && getent hosts api.localhost | grep -Eq "^(127\.0\.0\.1|::1)[[:space:]]"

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

RUN install -d -m 0755 /etc/apt/keyrings \
  && curl -fsSL --retry 3 --retry-delay 5 https://packages.microsoft.com/keys/microsoft.asc | gpg --dearmor -o /etc/apt/keyrings/microsoft.gpg \
  && echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/microsoft.gpg] https://packages.microsoft.com/repos/azure-cli/ noble main" > /etc/apt/sources.list.d/azure-cli.list \
  && apt-get update -qq \
  && apt-get install -y -qq --no-install-recommends azure-cli=2.93.0-1~noble \
  && rm -rf /var/lib/apt/lists/* \
  && az extension add --name azure-devops --only-show-errors \
  && az version >/dev/null

# Pinned downloads, one name:version:sha256 per tool; each download is checked
# against its sha256 before it is installed.
ARG CLI_TOOLS="\
  gh:2.106.0:a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033 \
  yq:4.54.3:129534601871538efe0ba4c5e62a34fb1d5f469bcb975c4fddeb467d82974973 \
  kubectl:1.37.3:9a1b55af2795b25dd288dbef62387db9b5530087ab918d28c6ad067f2e3cb07c \
  kind:0.33.0:aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d \
  kustomize:5.8.3:cb9e31198d3f63b44848bd0afc4c8efc56e6cfef9c93a4a39a211940e6decd61 \
  minikube:1.39.0:b738496da01be06bbaf80c688f57ce25acd3849fbb518155f3a88e03ef555aa4 \
  helm:3.22.1:896cf63684a42a723d61c980369d6e588330927deb13676ca0d85006dd6da0ea \
  packer:1.16.3:9d625866a239583652e6ea210234abfd6416a27459cd482e5a03a845b9726d6c \
  pulumi:3.278.0:bc1b25c6ae82793ba1f0b890b2a6c0d380652694e42e8a2556736071eda9f583 \
  bazelisk:1.28.1:22e7d3a188699982f661cf4687137ee52d1f24fec1ec893d91a6c4d791a75de8 \
  bicep:0.49.2:0ab9de90c2493f206f8281bae74f9ee2d5ed3605548dab1adf41fef185e1f7c5 \
  azcopy:10.34.2:36c875841adf5122fced85a1e6d2cf7ba6ea9a44897226bd4121609b57dd16b9 \
  aws:2.42.5:7694a5b0bdd31ddccdbe9c103849cfe1a2aa4b4768e803a50ae94610aa970800 \
  session-manager-plugin:1.2.896.0:53f51fcc67314a4bf85888a38a3967cd41f8d0f28a60a9469a63acf935ba713e \
  sam:1.174.1:34e0117b933482f4df54667af67e47fc82b087b64392304b1481442ca6da1005 \
  gcloud:594.0.1:8fc798fd0638428551f80277a568112d08afcf9cafd967d1cf39ae0918df2a1d"

RUN set -e; \
  fetch() { \
    curl -fsSL --retry 3 --retry-delay 5 -o "$3" "$2"; \
    echo "$1  $3" | sha256sum -c - >/dev/null; \
  }; \
  cd /tmp; \
  for entry in $CLI_TOOLS; do \
    name=${entry%%:*}; rest=${entry#*:}; v=${rest%%:*}; sum=${rest#*:}; \
    case $name in \
      gh) fetch "$sum" "https://github.com/cli/cli/releases/download/v$v/gh_${v}_linux_amd64.tar.gz" t.tgz; \
        tar xzf t.tgz --strip-components=2 -C /usr/local/bin "gh_${v}_linux_amd64/bin/gh" ;; \
      yq) fetch "$sum" "https://github.com/mikefarah/yq/releases/download/v$v/yq_linux_amd64" /usr/local/bin/yq ;; \
      kubectl) fetch "$sum" "https://dl.k8s.io/release/v$v/bin/linux/amd64/kubectl" /usr/local/bin/kubectl ;; \
      kind) fetch "$sum" "https://github.com/kubernetes-sigs/kind/releases/download/v$v/kind-linux-amd64" /usr/local/bin/kind ;; \
      kustomize) fetch "$sum" "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2Fv$v/kustomize_v${v}_linux_amd64.tar.gz" t.tgz; \
        tar xzf t.tgz -C /usr/local/bin kustomize ;; \
      minikube) fetch "$sum" "https://github.com/kubernetes/minikube/releases/download/v$v/minikube-linux-amd64" /usr/local/bin/minikube ;; \
      helm) fetch "$sum" "https://get.helm.sh/helm-v$v-linux-amd64.tar.gz" t.tgz; \
        tar xzf t.tgz --strip-components=1 -C /usr/local/bin linux-amd64/helm ;; \
      packer) fetch "$sum" "https://releases.hashicorp.com/packer/$v/packer_${v}_linux_amd64.zip" t.zip; \
        unzip -q -o t.zip packer -d /usr/local/bin ;; \
      pulumi) fetch "$sum" "https://github.com/pulumi/pulumi/releases/download/v$v/pulumi-v$v-linux-x64.tar.gz" t.tgz; \
        tar xzf t.tgz -C /opt; ln -sf /opt/pulumi/pulumi /usr/local/bin/pulumi ;; \
      bazelisk) fetch "$sum" "https://github.com/bazelbuild/bazelisk/releases/download/v$v/bazelisk-linux-amd64" /usr/local/bin/bazelisk; \
        ln -sf bazelisk /usr/local/bin/bazel ;; \
      bicep) fetch "$sum" "https://github.com/Azure/bicep/releases/download/v$v/bicep-linux-x64" /usr/local/bin/bicep ;; \
      azcopy) fetch "$sum" "https://github.com/Azure/azure-storage-azcopy/releases/download/v$v/azcopy_linux_amd64_$v.tar.gz" t.tgz; \
        tar xzf t.tgz --strip-components=1 -C /usr/local/bin "azcopy_linux_amd64_$v/azcopy"; \
        ln -sf azcopy /usr/local/bin/azcopy10 ;; \
      aws) fetch "$sum" "https://awscli.amazonaws.com/awscli-exe-linux-x86_64-$v.zip" t.zip; \
        unzip -q t.zip; ./aws/install; rm -rf aws ;; \
      session-manager-plugin) fetch "$sum" "https://s3.amazonaws.com/session-manager-downloads/plugin/$v/ubuntu_64bit/session-manager-plugin.deb" t.deb; \
        dpkg -i t.deb >/dev/null ;; \
      sam) fetch "$sum" "https://github.com/aws/aws-sam-cli/releases/download/v$v/aws-sam-cli-linux-x86_64.zip" t.zip; \
        unzip -q t.zip -d sam; ./sam/install; rm -rf sam ;; \
      gcloud) fetch "$sum" "https://dl.google.com/dl/cloudsdk/channels/rapid/downloads/google-cloud-cli-$v-linux-x86_64.tar.gz" t.tgz; \
        tar xzf t.tgz -C /opt; \
        /opt/google-cloud-sdk/install.sh --quiet --usage-reporting=false --path-update=false --command-completion=false >/dev/null; \
        for b in gcloud gsutil bq; do ln -sf /opt/google-cloud-sdk/bin/$b /usr/local/bin/$b; done ;; \
      *) echo "unknown tool $name" >&2; exit 1 ;; \
    esac; \
    rm -f t.tgz t.zip t.deb; \
  done; \
  chmod +x /usr/local/bin/*; \
  for b in gh yq kubectl kind kustomize minikube helm packer pulumi bazel bicep azcopy aws session-manager-plugin sam gcloud gsutil; do \
    command -v "$b" >/dev/null || { echo "missing $b" >&2; exit 1; }; \
  done

ARG GO_TOOLCHAINS="1.27.4:7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840 1.27.3:65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40 1.26.11:9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec 1.26.0:aac1b08a0fb0c4e0a7c1555beb7b59180b05dfc5a3d62e40e9de90cd42f88235"
ARG NODE_TOOLCHAINS="24.22.3:4f2b175a6d53a5c617a80dba2676238a0688cef28c6da4eba35c7d844e66fcfb 22.23.5:cdeb8670a0c81f51b4dc4ac61919f9b1ad917b304bf8221eb939570663d240f8"

# Ends by putting ubuntu-latest's default Node (Node 24, npm, npx, corepack) on
# PATH in /usr/local, for run steps that call them without setup-node. Hard
# links made in this same layer cost no space (the Blaxel image import needs
# about twice the image size in scratch, so every MB counts) and outlive
# job-started.sh, which wipes /opt/toolcache on reused sandboxes.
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
  done; \
  node_dir=$(ls -d /opt/toolcache/node/24.*/x64 | head -1); \
  cp -al "$node_dir/bin" "$node_dir/include" "$node_dir/lib" "$node_dir/share" /usr/local/

# Yarn Classic, which ubuntu-latest also has on PATH: workflows call `yarn`
# without installing it first.
ARG YARN_VERSION=1.22.22
ARG YARN_SHA256=88268464199d1611fcf73ce9c0a6c4d44c7d5363682720d8506f6508addf36a0

RUN set -e; \
  curl -fsSL --retry 3 --retry-delay 5 -o /tmp/yarn.tgz \
    "https://github.com/yarnpkg/yarn/releases/download/v${YARN_VERSION}/yarn-v${YARN_VERSION}.tar.gz"; \
  echo "${YARN_SHA256}  /tmp/yarn.tgz" | sha256sum -c -; \
  mkdir -p /opt/yarn; \
  tar xzf /tmp/yarn.tgz -C /opt/yarn --strip-components=1; \
  rm /tmp/yarn.tgz; \
  ln -sf /opt/yarn/bin/yarn /usr/local/bin/yarn; \
  ln -sf /opt/yarn/bin/yarnpkg /usr/local/bin/yarnpkg

# Smoke test: every tool our workflows call on Blaxel runners answers --version.
RUN set -e; \
  node --version | grep -q '^v24\.'; \
  npm --version; npx --version; corepack --version; \
  test "$(yarn --version)" = "${YARN_VERSION}"; \
  jq --version; yq --version; zip -v >/dev/null; git --version; git lfs version; \
  docker --version; docker buildx version; docker compose version; \
  gh --version; aws --version; az version >/dev/null; gcloud --version >/dev/null; \
  kubectl version --client; helm version; kind version; \
  python3 --version; pip3 --version; pipx --version; \
  make --version >/dev/null; gcc --version >/dev/null; cmake --version; ninja --version; \
  shellcheck --version >/dev/null; sqlite3 --version; \
  podman --version; buildah --version; skopeo --version; \
  rm -rf /root/.azure /root/.config/gcloud /root/.npm /root/.cache

COPY --from=sandbox-api /sandbox-api /usr/local/bin/sandbox-api

COPY hub/github-runner/entrypoint.sh /entrypoint.sh
COPY hub/github-runner/start-runner.sh /usr/local/bin/start-runner
COPY hub/github-runner/job-started.sh /usr/local/bin/job-started.sh
COPY hub/github-runner/clear-binfmt-misc.sh /usr/local/bin/clear-binfmt-misc
COPY hub/github-runner/stop-job-processes.sh /usr/local/bin/stop-job-processes
COPY hub/github-runner/mount-work.sh /usr/local/bin/mount-work
COPY hub/github-runner/localhost-names.sh /usr/local/bin/localhost-names
RUN chmod +x /entrypoint.sh /usr/local/bin/start-runner /usr/local/bin/job-started.sh /usr/local/bin/clear-binfmt-misc /usr/local/bin/stop-job-processes /usr/local/bin/mount-work /usr/local/bin/localhost-names

ENTRYPOINT ["/entrypoint.sh"]
