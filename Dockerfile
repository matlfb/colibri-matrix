FROM golang:1.26-alpine AS go-build
RUN apk add --no-cache gcc musl-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY pkg ./pkg
RUN CGO_ENABLED=1 go build -tags goolm -o /colibri-matrix ./cmd/colibri-matrix

FROM node:24-alpine AS node-build
WORKDIR /sidecar
COPY sidecar/package.json sidecar/package-lock.json ./
RUN npm ci --omit=dev
COPY sidecar/index.mjs ./

FROM node:24-alpine
RUN apk add --no-cache ca-certificates su-exec
COPY --from=go-build /colibri-matrix /usr/bin/colibri-matrix
COPY --from=node-build /sidecar /opt/colibri-matrix/sidecar
COPY docker-run.sh /docker-run.sh
VOLUME /data
WORKDIR /data
CMD ["/docker-run.sh"]
