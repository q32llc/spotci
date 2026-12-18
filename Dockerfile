FROM golang:1.26.0 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/controller ./cmd/controller && \
    CGO_ENABLED=0 go build -trimpath -o /out/console ./cmd/console && \
    CGO_ENABLED=0 go build -trimpath -o /out/mcp ./cmd/mcp
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/controller /controller
COPY --from=build /out/console /console
COPY --from=build /out/mcp /mcp
ENTRYPOINT ["/controller"]
