FROM golang:1.27-alpine AS builder

WORKDIR /app

# Go needs it to put the version in the build, which the logs have as service.version.
# Before copying anything so that it stays cached, and it isn't in the final image.
RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build ./cmd/popsocket

FROM alpine:3.24

WORKDIR /app

COPY --from=builder /app/popsocket .

# It doesn't write any files, and the port doesn't need more than this.
USER nobody

EXPOSE 8081

CMD ["./popsocket"]
