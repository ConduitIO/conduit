# sl-measure

This is the harness behind the object-size measurements in section 2b of
[the security data connectors design](../../../20261214-security-data-connectors.md) (2026-12-15).

- `gen` encodes N synthetic OCSF 1.3.0 events into typed Parquet. Each event has a random text message of `-pad`
  bytes. Encoding goes through the `s3` destination's own path: `ocsf.AvroSchema(class)`, then
  `typedparquet.CompileColumns`, then `Normalize`, then `Append`, then `WriteParquet`. It prints the time spent in
  normalize, in column append, and in record batch plus Parquet write, and the object size.
- `put` creates a bucket on a local MinIO (`http://localhost:9000`, the `conduit-connector-s3`
  `test/docker-compose.yml` credentials) and times `PutObject` with `If-None-Match: *` three times for each file.

The files are marked `//go:build ignore` so that they stay out of this repository's module. To run them, copy them
into a module that pins the versions they were measured with:

```sh
mkdir sl-measure && cd sl-measure && go mod init sl-measure
cp -r <this directory>/gen <this directory>/put .
sed -i '' '/^\/\/go:build ignore$/d' gen/main.go put/main.go   # GNU sed: sed -i '...'
go get github.com/conduitio/conduit-connector-s3@cf1b38e github.com/conduitio/conduit-processor-ocsf-validate@v0.1.0
go mod tidy
go run ./gen -n 380000 -pad 1000 -account 123456789012 -time 1797300000000 -codec zstd -out big.parquet
go run ./gen -n 95000 -pad 1000 -account 123456789012 -time 1797300000000 -codec zstd -out mid.parquet
go run ./put big.parquet mid.parquet
```
