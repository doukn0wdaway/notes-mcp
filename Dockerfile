FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/notesd ./cmd/notesd \
 && mkdir -p /out/data /out/backup

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/notesd /notesd
# /data and /backup exist in the image so the named volume inherits nonroot
# ownership on first creation; otherwise the distroless user cannot write.
COPY --from=build --chown=nonroot:nonroot /out/data /data
COPY --from=build --chown=nonroot:nonroot /out/backup /backup
ENV NOTES_ADDR=:8080 \
    NOTES_DB=/data/notes.db \
    NOTES_BACKUP_DIR=/backup
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/notesd"]
CMD ["serve"]
