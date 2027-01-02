import {
  CompleteMultipartUploadCommand, CreateMultipartUploadCommand, DeleteObjectCommand, GetObjectCommand, ListObjectsV2Command,
  PutObjectCommand, S3Client, UploadPartCommand,
} from '@aws-sdk/client-s3'
import assert from 'node:assert/strict'
import { Readable } from 'node:stream'

const s3 = new S3Client({ endpoint: process.env.ENDPOINT, forcePathStyle: true })
const call = (Command, more) => s3.send(new Command({ Bucket: 'me', ...more }))
const key = "js/it's (a) key!*"
await call(PutObjectCommand, { Key: key, Body: 'hello' })
await call(PutObjectCommand, { Key: 'js/stream', Body: Readable.from([Buffer.from('hello '), Buffer.from('stream')]), ContentLength: 12 })
assert.equal(await (await call(GetObjectCommand, { Key: 'js/stream' })).Body.transformToString(), 'hello stream')
assert.equal(await (await call(GetObjectCommand, { Key: key, Range: 'bytes=1-2' })).Body.transformToString(), 'el')
await assert.rejects(call(PutObjectCommand, { Key: key, Body: 'x', IfNoneMatch: '*' }), { name: 'PreconditionFailed' })
await assert.rejects(call(GetObjectCommand, { Key: 'js/none' }), { name: 'NoSuchKey' })
const { Contents } = await call(ListObjectsV2Command, { Prefix: 'js/' })
assert.deepEqual(Contents.map((o) => o.Key), [key, 'js/stream'])
const many = { Key: 'js/many' }
many.UploadId = (await call(CreateMultipartUploadCommand, many)).UploadId
const Parts = []
for (const [i, Body] of ['x'.repeat(5 << 20), 'end'].entries()) {
  const { ETag } = await call(UploadPartCommand, { ...many, PartNumber: i + 1, Body })
  Parts.push({ ETag, PartNumber: i + 1 })
}
await call(CompleteMultipartUploadCommand, { ...many, MultipartUpload: { Parts } })
assert.equal(await (await call(GetObjectCommand, { Key: many.Key, Range: 'bytes=-4' })).Body.transformToString(), 'xend')
for (const Key of [many.Key, key, 'js/stream']) await call(DeleteObjectCommand, { Key })
