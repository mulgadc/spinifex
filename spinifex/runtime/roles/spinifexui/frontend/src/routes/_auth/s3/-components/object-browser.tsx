import { keepPreviousData, useQuery } from "@tanstack/react-query"
import { Link, useNavigate } from "@tanstack/react-router"
import {
  ChevronLeft,
  ChevronRight,
  Download,
  File,
  Folder,
  Search,
} from "lucide-react"
import { type ReactNode, useEffect, useState } from "react"

import { BulkDelete } from "@/components/bulk-delete"
import {
  type DataColumn,
  DataTable,
  type SortState,
} from "@/components/data-table"
import { PanelSpinner } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { PageHeading } from "@/components/page-heading"
import { ResourceView } from "@/components/resource-view"
import { SelectionBar } from "@/components/selection-bar"
import { Button } from "@/components/ui/button"
import {
  InputGroup,
  InputGroupAddon,
  InputGroupInput,
} from "@/components/ui/input-group"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { type RowSelection, useRowSelection } from "@/hooks/use-row-selection"
import { CLOSED_PANEL } from "@/lib/panel-search"
import { formatDateTime, formatSize } from "@/lib/utils"
import {
  downloadObject,
  useDeleteObjects,
  useDeleteVersions,
} from "@/mutations/s3"
import {
  s3BucketObjectsQueryOptions,
  s3BucketVersionsQueryOptions,
  type VersionMarker,
} from "@/queries/s3"

import type { BrowserSearch } from "./browser-search"
import { BucketSectionNav } from "./bucket-section-nav"
import { ObjectDetails } from "./object-details"
import { extension, storageClassLabel } from "./object-labels"
import { type BrowserRow, browserRows, versionRows } from "./object-rows"
import { UploadButton } from "./upload-button"

// Each keystroke would otherwise be its own ListObjectsV2.
const FIND_DELAY_MS = 250

function typeLabel(row: BrowserRow): string {
  if (row.folder) {
    return "Folder"
  }

  if (row.deleteMarker) {
    return "Delete marker"
  }

  return extension(row.name) || "—"
}

const NAME_COLUMN: DataColumn<BrowserRow> = {
  id: "name",
  header: "Name",
  sortValue: (row) => row.name,
  cell: (row) => <NameCell row={row} />,
}

const TYPE_COLUMN: DataColumn<BrowserRow> = {
  id: "type",
  header: "Type",
  sortValue: (row) => (row.folder ? "" : typeLabel(row)),
  hideBelow: "md",
  cell: typeLabel,
}

const VERSION_COLUMN: DataColumn<BrowserRow> = {
  id: "version",
  header: "Version ID",
  cell: (row) =>
    row.versionId === undefined ? (
      "—"
    ) : (
      <span className="font-mono text-xs">
        {row.versionId}
        {row.latest && (
          <span className="ml-2 font-sans text-muted-foreground">current</span>
        )}
      </span>
    ),
}

const COLUMNS: DataColumn<BrowserRow>[] = [
  NAME_COLUMN,
  TYPE_COLUMN,
  {
    id: "modified",
    header: "Last modified",
    sortValue: (row) => row.modified?.getTime(),
    hideBelow: "sm",
    cell: (row) => (row.modified ? formatDateTime(row.modified) : "—"),
  },
  {
    id: "size",
    header: "Size",
    align: "end",
    sortValue: (row) => row.size,
    cell: (row) => (row.size === undefined ? "—" : formatSize(row.size)),
  },
  {
    id: "class",
    header: "Storage class",
    hideBelow: "lg",
    cell: (row) =>
      row.folder || row.deleteMarker
        ? "—"
        : storageClassLabel(row.storageClass ?? "STANDARD"),
  },
]

const VERSION_COLUMNS = [
  NAME_COLUMN,
  TYPE_COLUMN,
  VERSION_COLUMN,
  ...COLUMNS.slice(2),
]

// A null version is the key's placement record, which an unversioned or
// suspended write replaces, so a delete of it could remove unseen data.
function permanentlyDeletable(row: BrowserRow): boolean {
  return !row.folder && row.versionId !== "null"
}

function useDebounced(value: string, delay: number) {
  const [settled, setSettled] = useState(value)

  useEffect(() => {
    const timer = setTimeout(() => {
      setSettled(value)
    }, delay)

    return () => {
      clearTimeout(timer)
    }
  }, [value, delay])

  return settled
}

// Continuation tokens and markers only run forward, so the pages already
// visited are kept as a stack of the cursors that opened them.
function usePages<Cursor>(query: string) {
  const [tokens, setTokens] = useState<(Cursor | undefined)[]>([undefined])
  const [forQuery, setForQuery] = useState(query)

  if (query !== forQuery) {
    setForQuery(query)
    setTokens([undefined])
  }

  return {
    index: tokens.length - 1,
    token: tokens.at(-1),
    next: (token: Cursor) => {
      setTokens([...tokens, token])
    },
    previous: () => {
      setTokens(tokens.slice(0, -1))
    },
  }
}

// The folder's listing in either mode: ListObjectsV2 pages by continuation
// token, and ListObjectVersions by its key and version ID markers.
function useListing(
  bucket: string,
  folder: string,
  query: string,
  versions: boolean,
) {
  // Turning versions on or off starts again from the first page.
  const pageKey = `${versions}:${query}`
  const objectPages = usePages<string>(pageKey)
  const versionPages = usePages<VersionMarker>(pageKey)

  const objects = useQuery({
    ...s3BucketObjectsQueryOptions(bucket, query, objectPages.token),
    placeholderData: keepPreviousData,
    enabled: !versions,
  })

  const versionList = useQuery({
    ...s3BucketVersionsQueryOptions(bucket, query, versionPages.token),
    placeholderData: keepPreviousData,
    enabled: versions,
  })

  if (versions) {
    const { data } = versionList

    return {
      ...versionPages,
      error: versionList.error,
      loaded: data !== undefined,
      loading: versionList.isPlaceholderData,
      truncated: data?.IsTruncated === true,
      rows: versionRows(data, bucket, folder),
      next: () => {
        if (data?.NextKeyMarker) {
          versionPages.next({
            keyMarker: data.NextKeyMarker,
            versionIdMarker: data.NextVersionIdMarker,
          })
        }
      },
    }
  }

  const { data } = objects

  return {
    ...objectPages,
    error: objects.error,
    loaded: data !== undefined,
    loading: objects.isPlaceholderData,
    truncated: data?.IsTruncated === true,
    rows: browserRows(data, bucket, folder),
    next: () => {
      if (data?.NextContinuationToken) {
        objectPages.next(data.NextContinuationToken)
      }
    },
  }
}

// An object key can equal a version row ID, so a selection made in one mode
// never carries into the other.
function useBrowserSelection(
  rows: BrowserRow[],
  versions: boolean,
  open: string,
  closePanel: () => void,
) {
  const selection = useRowSelection(
    rows.map((row) => row.id),
    open !== "",
    closePanel,
  )

  const [mode, setMode] = useState(versions)

  if (mode !== versions) {
    setMode(versions)
    selection.clear()
  }

  return selection
}

interface ObjectBrowserProps {
  bucket: string
  // Empty at the bucket root, otherwise ends in "/".
  folder: string
  search: BrowserSearch
  onSearchChange: (search: Partial<BrowserSearch>) => void
}

export function ObjectBrowser({
  bucket,
  folder,
  search,
  onSearchChange,
}: ObjectBrowserProps) {
  const navigate = useNavigate()
  const [find, setFind] = useState("")
  const query = folder + useDebounced(find, FIND_DELAY_MS)
  const { versions } = search
  const listing = useListing(bucket, folder, query, versions)
  const { rows } = listing
  const [sort, setSort] = useState<SortState>()
  const open = versions ? "" : search.selected

  function closePanel() {
    onSearchChange(CLOSED_PANEL)
  }

  const selection = useBrowserSelection(rows, versions, open, closePanel)

  function openFolder(prefix: string) {
    void navigate({
      to: "/s3/ls/$bucket/$",
      params: { bucket, _splat: prefix },
      search: { versions },
    })
  }

  let table: ReactNode = <PanelSpinner />

  if (listing.error) {
    table = (
      <ErrorBanner
        error={listing.error}
        msg={versions ? "Failed to list versions" : "Failed to list objects"}
      />
    )
  } else if (listing.loaded) {
    let empty = `No objects in this ${folder ? "folder" : "bucket"} yet.`

    if (query !== folder) {
      empty = `No keys here start with “${query.slice(folder.length)}”.`
    }

    table = (
      <DataTable
        activeId={open || undefined}
        caption={`Objects in ${bucket}/${folder}`}
        columns={versions ? VERSION_COLUMNS : COLUMNS}
        empty={empty}
        getRowId={(row) => row.id}
        isRowActionable={versions ? permanentlyDeletable : undefined}
        // A version row opens nothing: the panel shows the current object.
        onRowClick={(id) => {
          if (id.endsWith("/")) {
            openFolder(id)
          } else if (!versions) {
            onSearchChange({ ...CLOSED_PANEL, selected: id })
          }
        }}
        onSelectedChange={selection.onSelectedChange}
        // Version rows keep S3's order, which groups each key's history.
        {...(versions ? {} : { sort, onSortChange: setSort })}
        rows={rows}
        selected={selection.selected}
      />
    )
  }

  let panel: ReactNode = null

  if (open) {
    panel = (
      <ObjectDetails
        bucket={bucket}
        key={open}
        objectKey={open}
        onClose={closePanel}
        onTabChange={(tab) => {
          onSearchChange({ tab })
        }}
        tab={search.tab}
      />
    )
  }

  return (
    <ResourceView panel={panel}>
      <PageHeading
        actions={<UploadButton bucket={bucket} prefix={folder} />}
        title={bucket}
      />

      <BucketSectionNav bucket={bucket} />

      <PathCrumbs bucket={bucket} folder={folder} versions={versions} />

      <div className="mb-3 flex flex-wrap items-center gap-x-6 gap-y-3">
        <InputGroup className="w-full sm:w-96">
          <InputGroupAddon>
            <Search />
          </InputGroupAddon>
          <InputGroupInput
            aria-label="Find objects by prefix"
            onChange={(event) => {
              setFind(event.target.value)
            }}
            placeholder={`Find by prefix in ${folder || `${bucket}/`}`}
            type="search"
            value={find}
          />
        </InputGroup>
        <div className="flex items-center gap-2 text-sm">
          <Switch
            checked={versions}
            id="show-versions"
            onCheckedChange={(checked) => {
              onSearchChange({ ...CLOSED_PANEL, versions: checked })
            }}
          />
          <Label htmlFor="show-versions">Show versions</Label>
        </div>
      </div>

      {selection.ids.length > 0 && (
        <BrowserSelectionBar
          bucket={bucket}
          folder={folder}
          onDeleted={(ids) => {
            selection.drop(ids)

            if (ids.includes(open)) {
              closePanel()
            }
          }}
          rows={rows}
          selection={selection}
          versions={versions}
        />
      )}

      {table}

      <nav
        aria-label="Pages"
        className="mt-3 flex items-center justify-end gap-2 text-sm text-muted-foreground"
      >
        <span aria-live="polite" className="mr-auto">
          {listing.loading
            ? `Loading page ${listing.index + 1}…`
            : listing.loaded &&
              `Page ${listing.index + 1} · ${rows.length} ${rows.length === 1 ? "item" : "items"}`}
        </span>
        {/* A listing that fits on one page has nowhere to go. */}
        {(listing.index > 0 || listing.truncated) && (
          <>
            <Button
              disabled={listing.index === 0}
              onClick={() => {
                selection.clear()
                listing.previous()
              }}
              size="sm"
              variant="outline"
            >
              <ChevronLeft data-icon="inline-start" />
              Previous
            </Button>
            <Button
              disabled={!listing.truncated || listing.loading}
              onClick={() => {
                selection.clear()
                listing.next()
              }}
              size="sm"
              variant="outline"
            >
              Next
              <ChevronRight data-icon="inline-end" />
            </Button>
          </>
        )}
      </nav>
    </ResourceView>
  )
}

interface BrowserSelectionBarProps {
  bucket: string
  folder: string
  versions: boolean
  rows: BrowserRow[]
  selection: RowSelection
  onDeleted: (ids: string[]) => void
}

// With versions shown, Download fetches the selected version and Delete
// removes versions for good, behind the phrase the S3 console asks for.
function BrowserSelectionBar({
  bucket,
  folder,
  versions,
  rows,
  selection,
  onDeleted,
}: BrowserSelectionBarProps) {
  const deleteObjects = useDeleteObjects(bucket)
  const deleteVersions = useDeleteVersions(bucket)
  const [downloadError, setDownloadError] = useState<Error | null>(null)
  const rowsById = new Map(rows.map((row) => [row.id, row]))
  const objectIds = selection.ids.filter((id) => !id.endsWith("/"))
  const [single] = objectIds
  const singleRow = single === undefined ? undefined : rowsById.get(single)

  async function download(row: BrowserRow) {
    setDownloadError(null)

    try {
      await downloadObject(bucket, row.key, row.versionId)
    } catch (error) {
      setDownloadError(new Error("Failed to download object", { cause: error }))
    }
  }

  function versionLabel(id: string) {
    const row = rowsById.get(id)

    if (!row) {
      return id
    }

    return `${row.name} · ${row.deleteMarker ? "delete marker " : ""}${row.versionId ?? ""}`
  }

  return (
    <SelectionBar
      count={selection.ids.length}
      footer={
        downloadError && (
          <ErrorBanner error={downloadError} msg="Failed to download object" />
        )
      }
      onClear={selection.clear}
    >
      {singleRow && objectIds.length === 1 && !singleRow.deleteMarker && (
        <Button
          onClick={() => {
            void download(singleRow)
          }}
          size="sm"
          variant="outline"
        >
          <Download data-icon="inline-start" />
          Download
        </Button>
      )}
      {versions ? (
        <BulkDelete
          confirmPhrase="permanently delete"
          deleteMany={deleteVersions}
          description="Deleting a version or a delete marker cannot be undone. When the current entry of an object is deleted, its newest remaining entry becomes current, and the object stays hidden if that entry is a delete marker or none remains."
          ids={selection.ids}
          label={versionLabel}
          noun={["version", "versions"]}
          onDeleted={onDeleted}
        />
      ) : (
        <BulkDelete
          confirmPhrase="delete"
          deleteMany={deleteObjects}
          description="Deleting a folder deletes every object under it. This cannot be undone."
          ids={selection.ids}
          label={(id) => id.slice(folder.length)}
          noun={["item", "items"]}
          onDeleted={onDeleted}
        />
      )}
    </SelectionBar>
  )
}

const NAME_LINK =
  "inline-flex max-w-xl min-w-0 items-center gap-2 rounded-sm font-medium text-primary hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"

// A folder links into itself; an object opens its panel beside the list.
function NameCell({ row }: { row: BrowserRow }) {
  const name = (
    <span className="truncate" title={row.id}>
      {row.name}
    </span>
  )

  if (row.folder) {
    return (
      <Link
        className={NAME_LINK}
        params={{ bucket: row.bucket, _splat: row.id }}
        search={(previous) => ({ versions: previous.versions })}
        to="/s3/ls/$bucket/$"
      >
        <Folder aria-hidden className="size-4 shrink-0" />
        {name}
      </Link>
    )
  }

  if (row.versionId !== undefined) {
    return (
      <span className="inline-flex max-w-xl min-w-0 items-center gap-2">
        <File aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        {name}
      </span>
    )
  }

  return (
    <Link
      className={NAME_LINK}
      search={(previous) => ({
        ...previous,
        ...CLOSED_PANEL,
        selected: row.id,
      })}
      to="."
    >
      <File aria-hidden className="size-4 shrink-0 text-muted-foreground" />
      {name}
    </Link>
  )
}

function PathCrumbs({
  bucket,
  folder,
  versions,
}: {
  bucket: string
  folder: string
  versions: boolean
}) {
  const parts = folder.split("/").filter(Boolean)

  return (
    <nav aria-label="Folder path" className="mb-4">
      <ol className="flex flex-wrap items-center font-mono text-sm text-muted-foreground">
        <li>
          <Link
            className="rounded-sm hover:text-foreground hover:underline"
            to="/s3/ls"
          >
            s3://
          </Link>
        </li>
        <li>
          {parts.length === 0 ? (
            <span aria-current="page" className="text-foreground">
              {bucket}
            </span>
          ) : (
            <Link
              className="rounded-sm hover:text-foreground hover:underline"
              params={{ bucket }}
              search={{ versions }}
              to="/s3/ls/$bucket"
            >
              {bucket}
            </Link>
          )}
        </li>
        {parts.map((part, index) => {
          const prefix = `${parts.slice(0, index + 1).join("/")}/`
          const last = index === parts.length - 1

          return (
            <li className="flex items-center" key={prefix}>
              <span aria-hidden className="px-1">
                /
              </span>
              {last ? (
                <span aria-current="page" className="text-foreground">
                  {part}
                </span>
              ) : (
                <Link
                  className="rounded-sm hover:text-foreground hover:underline"
                  params={{ bucket, _splat: prefix }}
                  search={{ versions }}
                  to="/s3/ls/$bucket/$"
                >
                  {part}
                </Link>
              )}
            </li>
          )
        })}
        <li aria-hidden className="pl-1">
          /
        </li>
      </ol>
    </nav>
  )
}
