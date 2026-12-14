import type {
  ListObjectsV2CommandOutput,
  ListObjectVersionsCommandOutput,
} from "@aws-sdk/client-s3"

import { compareKeys, versionRowId } from "@/lib/s3-versions"

export interface BrowserRow {
  bucket: string
  // The full key, or for a folder the full prefix ending in "/", or for a
  // version its versionRowId.
  id: string
  // The full key, or the full prefix of a folder.
  key: string
  name: string
  folder: boolean
  size?: number
  modified?: Date
  storageClass?: string
  versionId?: string
  latest?: boolean
  deleteMarker?: boolean
}

function folderRows(
  prefixes: { Prefix?: string }[] | undefined,
  bucket: string,
  folder: string,
): BrowserRow[] {
  return (prefixes ?? []).flatMap(({ Prefix }) =>
    Prefix
      ? [
          {
            bucket,
            id: Prefix,
            key: Prefix,
            name: Prefix.slice(folder.length),
            folder: true,
          },
        ]
      : [],
  )
}

// Folders first, as S3 lists them separately, then the page's objects. The
// folder itself can appear as a zero-byte key and is left out.
export function browserRows(
  page: ListObjectsV2CommandOutput | undefined,
  bucket: string,
  folder: string,
): BrowserRow[] {
  const objects = (page?.Contents ?? []).flatMap((object) =>
    object.Key && object.Key !== folder
      ? [
          {
            bucket,
            id: object.Key,
            key: object.Key,
            name: object.Key.slice(folder.length),
            folder: false,
            size: object.Size,
            modified: object.LastModified,
            storageClass: object.StorageClass,
          },
        ]
      : [],
  )

  return [...folderRows(page?.CommonPrefixes, bucket, folder), ...objects]
}

// S3 lists versions and delete markers apart; the browser shows them as one
// list per key, the current entry first, then newest first.
export function versionRows(
  page: ListObjectVersionsCommandOutput | undefined,
  bucket: string,
  folder: string,
): BrowserRow[] {
  const entries: BrowserRow[] = []

  for (const version of page?.Versions ?? []) {
    if (version.Key && version.VersionId) {
      entries.push({
        bucket,
        id: versionRowId(version.Key, version.VersionId),
        key: version.Key,
        name: version.Key.slice(folder.length),
        folder: false,
        size: version.Size,
        modified: version.LastModified,
        storageClass: version.StorageClass,
        versionId: version.VersionId,
        latest: version.IsLatest === true,
      })
    }
  }

  for (const marker of page?.DeleteMarkers ?? []) {
    if (marker.Key && marker.VersionId) {
      entries.push({
        bucket,
        id: versionRowId(marker.Key, marker.VersionId),
        key: marker.Key,
        name: marker.Key.slice(folder.length),
        folder: false,
        modified: marker.LastModified,
        versionId: marker.VersionId,
        latest: marker.IsLatest === true,
        deleteMarker: true,
      })
    }
  }

  entries.sort(
    (a, b) =>
      compareKeys(a.key, b.key) ||
      Number(b.latest) - Number(a.latest) ||
      (b.modified?.getTime() ?? 0) - (a.modified?.getTime() ?? 0),
  )

  return [...folderRows(page?.CommonPrefixes, bucket, folder), ...entries]
}
