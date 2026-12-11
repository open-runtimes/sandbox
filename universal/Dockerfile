# The universal sandbox image: one Debian workspace with the languages and tools
# people reach for first already installed, so a sandbox needs no image choice
# and no setup before its first command. It serves nothing itself: the
# orchestrator copies the agent into the workspace and runs it, as for any
# other image.
#
# Languages are managed by mise (https://mise.jdx.dev) from mise.toml, so users
# switch or add versions with the same tool the image was built with. The base
# is buildpack-deps, the full Debian variant behind the official language
# images: gcc, make and the -dev headers native npm, pip and cargo builds need.
# The base is pinned by digest and mise by checksum: an image that runs
# untrusted code should never change underfoot.
FROM buildpack-deps:trixie@sha256:53cc146418fe93a530d1e2dc2deac5ed5b075e3612d5e17ab3b5f6bfaade48fb

ARG TARGETARCH
ARG MISE_VERSION=2026.12.6
ARG MISE_SHA256_AMD64=073b574ef96a105ce36b0a7cfd714f5f2030b4da6639a5189e08cf95d32377a8
ARG MISE_SHA256_ARM64=b9feb492d97f0005cb26c6f3be4a7f217cd14937be6d3eae1214254e1cf2a8b6

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

# Everyday shell, network and database tools. The lists are dropped: apt-get
# update works in a running sandbox, which runs as root.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        bash-completion \
        build-essential \
        cmake \
        dnsutils \
        fd-find \
        gh \
        git-lfs \
        htop \
        iproute2 \
        iputils-ping \
        jq \
        less \
        lsof \
        nano \
        netcat-openbsd \
        pkg-config \
        postgresql-client \
        psmisc \
        redis-tools \
        ripgrep \
        rsync \
        sqlite3 \
        tmux \
        tree \
        vim \
        zip \
        zstd \
    && ln -s /usr/bin/fdfind /usr/local/bin/fd \
    && rm -rf /var/lib/apt/lists/*

RUN case "$TARGETARCH" in \
        amd64) arch=x64; sum="$MISE_SHA256_AMD64" ;; \
        arm64) arch=arm64; sum="$MISE_SHA256_ARM64" ;; \
        *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac \
    && curl -fsSL -o /tmp/mise.tar.gz \
        "https://github.com/jdx/mise/releases/download/v${MISE_VERSION}/mise-v${MISE_VERSION}-linux-${arch}.tar.gz" \
    && echo "$sum  /tmp/mise.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/mise.tar.gz -C /tmp \
    && install -m 0755 /tmp/mise/bin/mise /usr/local/bin/mise \
    && rm -rf /tmp/mise /tmp/mise.tar.gz

# Tools live outside HOME and the system config holds their versions, so a
# user's own `mise use -g` (~/.config/mise) layers over them. The shims on the
# PATH reach every shell, interactive or not: the agent runs commands through
# `sh -c`, which never sources an rc file.
ENV MISE_DATA_DIR=/usr/local/share/mise \
    MISE_CACHE_DIR=/var/cache/mise \
    MISE_YES=1 \
    RUSTUP_HOME=/usr/local/rustup \
    CARGO_HOME=/usr/local/cargo \
    PATH=/usr/local/share/mise/shims:/usr/local/cargo/bin:/root/.local/bin:/root/go/bin:$PATH \
    # pip refuses installs outside a venv on Debian (PEP 668). A sandbox is
    # disposable, so `pip install` works as people expect.
    PIP_BREAK_SYSTEM_PACKAGES=1

COPY mise.toml /etc/mise/config.toml

RUN mise install \
    && mise reshim \
    && rm -rf /var/cache/mise /root/.cache /root/.npm \
    && echo 'eval "$(mise activate bash)"' >> /etc/bash.bashrc \
    && mise ls

WORKDIR /root
CMD ["bash"]
