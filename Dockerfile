FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

RUN apk add --no-cache ca-certificates
COPY dist/s3cache /usr/local/bin/s3cache

ENTRYPOINT ["/usr/local/bin/s3cache"]
