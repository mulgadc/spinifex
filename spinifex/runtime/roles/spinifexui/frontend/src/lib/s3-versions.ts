// A version row is named "<key> version <id>", which also reads well as the
// row's checkbox label. Version IDs are URL-ready and hold no space, so the
// last separator is always the one added here.
const SEPARATOR = " version "

export interface VersionRef {
  key: string
  versionId: string
}

export function versionRowId(key: string, versionId: string): string {
  return `${key}${SEPARATOR}${versionId}`
}

export function splitVersionRowId(id: string): VersionRef {
  const at = id.lastIndexOf(SEPARATOR)

  return { key: id.slice(0, at), versionId: id.slice(at + SEPARATOR.length) }
}

const encoder = new TextEncoder()

// S3 orders keys by their UTF-8 bytes. The `<` operator compares UTF-16 units
// instead, and puts U+10000 before U+E000.
export function compareKeys(a: string, b: string): number {
  const left = encoder.encode(a)
  const right = encoder.encode(b)

  for (let index = 0; index < Math.min(left.length, right.length); index++) {
    const difference = (left[index] ?? 0) - (right[index] ?? 0)

    if (difference !== 0) {
      return difference
    }
  }

  return left.length - right.length
}
