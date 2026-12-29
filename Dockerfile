# syntax=docker/dockerfile:1

# ---------- build ----------
FROM golang:1.27.5-alpine AS build

WORKDIR /src

# Cache module downloads separately from source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/freetoken ./cmd/freetoken

# ---------- runtime ----------
# distroless/static contains CA certificates and timezone data, no shell or
# package manager, and runs as an unprivileged user.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/freetoken /usr/local/bin/freetoken

USER nonroot:nonroot
EXPOSE 8080 8081

ENTRYPOINT ["/usr/local/bin/freetoken"]
CMD ["serve"]
