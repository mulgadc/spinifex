import { TextDecoderStream } from "node:stream/web"

// The vm pool gives each test file a fresh context without TextDecoderStream.
// Node's class is needed: a fetch body refuses a stream from another realm.
if (!("TextDecoderStream" in globalThis)) {
  Object.assign(globalThis, { TextDecoderStream })
}
