# Server phòng realtime — build context = thư mục rooms/. Image cuối: distroless nonroot (không shell, không root).
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /rooms .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /rooms /rooms
USER nonroot:nonroot
EXPOSE 8090
ENTRYPOINT ["/rooms"]
