# internal/seal

The encrypted object and the space keys.

| File | What it holds |
|---|---|
| `object.go` | `Encrypt`, `Decrypt`, `DecryptRange`, `Size`, `PlainSize` |
| `spacekey.go` | `Keys`: makes a sealed space key, opens it, holds it for a while |

## Use

```go
sealed, err := keys.Make(ctx, prefix)          // for a new header
key, err := keys.Open(ctx, prefix, sealed)     // a copy
body := seal.Encrypt(key, fullName, plaintext) // or Decrypt, DecryptRange
clear(key)
```

`Keys.Run(ctx)` drops keys as their hold ends and all of them when `ctx` ends. `Keys.Forget(prefix)` drops one now.

## Depends on

The standard library (`crypto/aes`, `crypto/cipher`, `crypto/hkdf`) and `odin/pkg`: `clock`, `errs`, `ids`, `logx`, `sealer`.

## The form of an object

```
bytes 0..3    "ODM1"
bytes 4..19   salt: 16 random bytes, new for every write
then pieces   AES-256-GCM(key, nonce, plaintext piece, aad): the piece's bytes, then a tag of 16 bytes
```

- `key` = HKDF-SHA-256 with the space key as the secret, the salt, and as info `odin-muninn-object-v1`, a zero byte and the object's full name: 32 bytes.
- A plaintext piece is 1,048,576 bytes. The last one may be shorter. An empty file is one empty piece, and after another piece there is never an empty one.
- `nonce` = 4 zero bytes, then the number of the piece, from 0, as 8 bytes, big-endian. The key is new for every write, so no nonce is used twice with one key.
- `aad` = the object's full name, a zero byte, the number of the piece as 8 bytes, then one byte: 1 for the last piece, else 0.
- An object of `n` pieces is `20 + n * 16` bytes longer than its file.

## Rules

- A name is the object's full name in the bucket, with the space's prefix.
- `Decrypt` gives out no byte of a piece before the piece's tag is checked. It gives the pieces before a fault. A caller that has sent some of them must break off its answer, not end it as if it were whole.
- `ErrCorrupt` is about the object, `ErrSource` about what it was read from.
- `DecryptRange` takes the last piece from the size. Compare `PlainSize(size)` with the size the commit records.
- `ErrSpaceKey` is a sealed key that does not open. A key service that is away is `key_service_unavailable`.
- No key and no byte of a file goes into an error, a log, a cache or a file on a disk.

## What Go does not let us overwrite

`Keys` overwrites the keys it holds when it drops them, and a derived object key once the cipher is made. These copies stay in memory until Go reuses it:

- the cipher's own expanded key, and its state while a reader or a writer lives;
- the copies inside `HKDF` and `HMAC`;
- the copies the key service client makes while it sends and reads a space key (request, JSON and base64 text);
- any copy the runtime makes when it grows a stack or moves a value.

Plaintext buffers of a finished read are not overwritten.

## Test

```sh
go test -race ./internal/seal
```

The vectors in `object_test.go` were computed outside this code, with OpenSSL through Node.
