# One Dockerfile for all services: docker build --build-arg SERVICE=gateway .
# The React app is built in its own stage and only shipped with bff (WEB_DIR=/web).
FROM node:22-alpine AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM golang:1.27-alpine AS build
ARG SERVICE
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${SERVICE}

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
COPY --from=build /src/tools.yaml /etc/agent-platform/tools.yaml
COPY --from=web /web/dist /web
EXPOSE 8080
ENTRYPOINT ["/app"]
