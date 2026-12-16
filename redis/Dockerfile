FROM golang:1.27-alpine

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY main.go streams.go ./
RUN go build -mod=readonly -o /usr/local/bin/redis-bench .

ENTRYPOINT ["/usr/local/bin/redis-bench"]
