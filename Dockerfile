# ---- build ----
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /bin/profiler .

# ---- run ----
FROM alpine:3.20
RUN adduser -D -u 10001 app
COPY --from=build /bin/profiler /bin/profiler
USER app
EXPOSE 8080
ENTRYPOINT ["/bin/profiler"]
