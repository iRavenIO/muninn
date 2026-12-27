# internal/embed

The one client of Huginn: `POST /huginn/v1/embeddings` with the name `muninn.embed.name` and the key `muninn.embed.key`. `embedtest` is a Huginn for tests.

## Use

`(&embed.Client{BaseURL: ..., Name: ..., Key: ...}).Embed(ctx, embed.Query, texts)` gives a vector for each text, or none at all.

## Depends on

`internal/domain` and `odin/pkg`.

## Rules

- A call has at most 64 texts and 100,000 characters, and 30 seconds. One that nobody answered is made once more.
- Without a name or a key: `embed_unavailable`. Refused, away or not understood: `store_unavailable` with the reason. A text that is not taken: `ErrInput`.
- The key and the texts go to Huginn alone: no redirect is followed. No text, vector or key is in a log or an error.

## Test

```sh
go test -race ./internal/embed
```
