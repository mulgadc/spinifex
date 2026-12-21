// What a table shows with no rows. The empty text applies only after a
// successful read; a refused or pending read must not look like no data.
export function tableEmpty(
  query: { isSuccess: boolean; isError: boolean },
  emptyText: string,
): string {
  if (query.isSuccess) {
    return emptyText
  }

  return query.isError ? "Did not load. See the error above." : "Loading…"
}
