FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod main.go main_test.go index.html ./
RUN go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /derbent .
FROM alpine:3.23
RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 app
COPY --from=build /derbent /usr/local/bin/derbent
USER 10001
ENV LISTEN_ADDR=0.0.0.0:8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/derbent"]
