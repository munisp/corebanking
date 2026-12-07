FROM golang:1.22-alpine AS build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /tenant-data-browser .

FROM alpine:3.20
RUN adduser -D -u 10001 appuser
USER appuser
COPY --from=build /tenant-data-browser /tenant-data-browser
EXPOSE 8151
ENTRYPOINT ["/tenant-data-browser"]
