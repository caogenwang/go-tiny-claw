FROM m.daocloud.io/docker.io/library/golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
RUN go mod download
COPY cmd/claw/ ./cmd/claw/
COPY cmd/web/ ./cmd/web/
COPY internal/ ./internal/
COPY skills/ ./skills/
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/claw ./cmd/claw \
    && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/claw-web ./cmd/web

# Node.js is included for stdio MCP servers; no npm download is needed at run time.
FROM m.daocloud.io/docker.io/library/node:22-bookworm-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends bash ca-certificates git \
    && rm -rf /var/lib/apt/lists/*
ARG MCP_FILESYSTEM_VERSION=2025.8.21
RUN npm install --global --ignore-scripts "@modelcontextprotocol/server-filesystem@${MCP_FILESYSTEM_VERSION}" \
    && npm cache clean --force
COPY --from=build /out/claw /usr/local/bin/claw
COPY --from=build /out/claw-web /usr/local/bin/claw-web
EXPOSE 8787
RUN mkdir -p /workspace /home/claw && chown node:node /workspace /home/claw
ENV HOME=/home/claw \
    NPM_CONFIG_CACHE=/home/claw/.npm
WORKDIR /workspace
USER node
ENTRYPOINT ["/usr/local/bin/claw"]
