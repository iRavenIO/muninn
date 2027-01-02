# internal

All the Go code of Muninn but its settings.

| Directory | What it holds |
|---|---|
| [`app`](app/README.md) | the start of every service |
| [`alert`](alert/README.md) | telling an administrator once, and when it is over |
| [`domain`](domain/README.md) | types and rules that touch neither a store nor HTTP |
| [`notes`](notes/README.md) | reading the links, tags and front matter of a note |
| [`seal`](seal/README.md) | the encrypted object and the space keys |
| [`space`](space/README.md) | the objects of one space |
| [`who`](who/README.md) | who may do what, the access record, consent |
| [`rqstore`](rqstore/README.md) | every SQL statement |
| [`store`](store/README.md) | the routes of the service `store` |
| [`data`](data/README.md) | the routes of the service `data` |
| [`s3`](s3/README.md) | the calls of the service `s3` |
| [`s3/sign`](s3/sign/README.md) | the signature of a request to the S3 door, and the body that it covers |
| [`search`](search/README.md) | the search index of a space: its pieces, its words, and how two lists become one |
| [`embed`](embed/README.md) | the calls that ask Huginn for vectors |
| [`ledger`](ledger/README.md) | tells Vör, the ledger, of who reaches a shared space and of what was erased |
| [`index`](index/README.md) | the work of the service `index` |
| [`show`](show/README.md) | what more than one service says of a file |
| [`sqlbox`](sqlbox/README.md) | SQL of a stranger on one table file, and nothing else |
| [`template`](template/README.md) | the files that the steps of a template make |
| [`vec`](vec/README.md) | collections of vectors: their files, and the search |
