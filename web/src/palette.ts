// palette.ts — the command palette's typeahead law (LIA-956). Pure: no DOM,
// no network, unit-testable like search-scope.ts. The palette itself lives in
// main.ts — it drives the page-scope handlers (openView, openNewTask, the
// overlay); this module owns only the filter rule and the row shape.

export interface PaletteItem {
  label: string;
  keys?: string; // the row's shortcut key, shown beside the label (LIA-301 vocabulary)
}

/* paletteFilter — the typeahead rule: trim the query; empty returns the
   whole list unchanged (same order — the highlight index follows it);
   otherwise a case-insensitive substring match on the label OR the row's
   shortcut key (typing "f" finds events, "/" finds focus search). */
export function paletteFilter<T extends PaletteItem>(items: T[], query: string): T[] {
  const q = query.trim().toLowerCase();
  if (!q) return items;
  return items.filter(
    (it) =>
      it.label.toLowerCase().includes(q) ||
      (it.keys ?? "").toLowerCase().includes(q),
  );
}