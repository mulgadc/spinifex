import { z } from "zod"

import {
  CLOSED_PANEL,
  type PanelSearch,
  panelSearchFields,
} from "@/lib/panel-search"

// The object browser's URL state: the panel, and whether versions show.
/* oxlint-disable promise/prefer-await-to-then -- zod's .catch() supplies a schema fallback, not a promise handler */
export const browserSearchFields = {
  ...panelSearchFields,
  versions: z.boolean().default(false).catch(false),
}
/* oxlint-enable promise/prefer-await-to-then */

export interface BrowserSearch extends PanelSearch {
  versions: boolean
}

// The defaults stripped from the URL. Closing the panel keeps `versions`.
export const BROWSER_DEFAULTS = {
  ...CLOSED_PANEL,
  versions: false,
} satisfies BrowserSearch
