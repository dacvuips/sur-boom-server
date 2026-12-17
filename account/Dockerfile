# Server tài khoản — build context = thư mục account/. Image cuối: distroless nonroot (không shell, không root).
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /account .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /account /account
USER nonroot:nonroot
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=4s --retries=3 CMD ["/account", "healthcheck"]
ENTRYPOINT ["/account"]
