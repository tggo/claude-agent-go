# Runserver image: cmd/cag-runserver next to a pinned Claude Code CLI, for
# driving claude from another process through transport.Remote (the iamhero
# assistant case). Build from the repo root:
#   docker build -f runserver/Dockerfile -t claude-agent-go/runserver:2.1.332 .
#
# Run it locked down, publishing the port on loopback only:
#   docker run -d --name cag-runserver \
#     -p 127.0.0.1:8090:8090 \
#     --read-only --tmpfs /tmp --tmpfs /home/agent:uid=1000,gid=1000 \
#     --cap-drop ALL --security-opt no-new-privileges --pids-limit 1024 \
#     --memory 4g --cpus 2 \
#     -e RUNSERVER_SECRET -e ANTHROPIC_BASE_URL -e ANTHROPIC_API_KEY \
#     claude-agent-go/runserver:2.1.332
#
# Runs share this container with the server. For a box per run, build your own
# server with runserver.Handler and a sandbox transport instead.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /cag-runserver ./cmd/cag-runserver

FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION=2.1.332
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION} \
 && npm cache clean --force
COPY --from=build /cag-runserver /usr/local/bin/cag-runserver
USER 1000:1000
ENV HOME=/home/agent DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
    RUNSERVER_ADDR=0.0.0.0:8090
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/cag-runserver"]
