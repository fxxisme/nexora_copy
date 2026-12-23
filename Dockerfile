ARG BUILDPLATFORM
ARG TARGETPLATFORM
ARG TARGETARCH

FROM --platform=$BUILDPLATFORM node:22-alpine AS web-build
WORKDIR /app/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY VERSION /app/VERSION
COPY web ./
RUN NEXT_PUBLIC_APP_VERSION="$(cat /app/VERSION)" npm run build -- --webpack

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS go-build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/nexora ./cmd/server

FROM alpine:3.20 AS app
WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H app && mkdir -p /app/data /app/web_dist \
    && ln -s data/config.json /app/config.json \
    && ln -s data/.env /app/.env \
    && chown -R app:app /app
COPY --from=go-build /out/nexora /app/nexora
COPY --from=web-build /app/web/out /app/web_dist
COPY VERSION ./
USER app
EXPOSE 80
ENV CHATGPT2API_ADDR=:80
CMD ["/app/nexora"]
