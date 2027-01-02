# internal/s3/sign

AWS Signature Version 4, as the S3 door needs it, and the body of a put in each form that the clients send.

| File | What it does |
|---|---|
| `sign.go` | `Secret`; `Read`: the form and the time of a signature, and the token; `Check`: the signature |
| `body.go` | `Body`: the bytes without the frame of their pieces, with every signature and sum compared |
| `testdata/*.http` | requests of boto3, the SDK for JavaScript, aws and rclone, recorded with a token that opens nothing |

## Rules

- A header that begins with `x-amz-` must be signed.
- A body ends with an error, and never with `io.EOF`, when anything about it is wrong.
- A signature in the address is refused.

## Test

```sh
go test -race ./internal/s3/sign
```
