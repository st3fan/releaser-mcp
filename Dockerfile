FROM golang:1.27.3 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
RUN CGO_ENABLED=0 go build -trimpath -o /out/releaser ./cmd/releaser

FROM docker:29.10.0-cli
RUN apk add --no-cache git openssh-client
COPY --from=build /out/releaser /usr/local/bin/releaser
ENTRYPOINT ["/usr/local/bin/releaser"]
