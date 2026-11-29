type KeyValueStore = Pick<Storage, "getItem" | "setItem" | "removeItem">

export const OWNER_KEY = "spinifex-migration-owner"

// A tag for the signed-in session, so that stored preview records never
// reach the next session in the same tab. It stores no credential.
export function sessionTag(accessKeyId: string | undefined): string {
  let hash = 7

  for (const char of accessKeyId ?? "") {
    hash = (hash * 131 + (char.codePointAt(0) ?? 0)) % 2_147_483_647
  }

  return hash.toString(36)
}

// Removes the stored records of another session. Returns true when it did.
export function claimStorage(
  storage: KeyValueStore,
  tag: string,
  keys: readonly string[],
): boolean {
  if (storage.getItem(OWNER_KEY) === tag) {
    return false
  }

  for (const key of keys) {
    storage.removeItem(key)
  }

  storage.setItem(OWNER_KEY, tag)

  return true
}
