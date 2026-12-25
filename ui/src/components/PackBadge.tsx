/**
 * Marks an entry that comes from a mock pack. Such an entry is read-only in
 * the management API (409 on any change), so the pages show this badge in
 * place of the edit and delete controls.
 */
export function PackBadge({ source }: { source: string }) {
  return (
    <span
      className="text-xs px-1.5 py-0.5 rounded font-mono bg-sky-900/30 text-sky-300 whitespace-nowrap"
      title={`Read-only: comes from pack ${source}. Change it in the pack, or override it by defining an entry with the same id in your config.`}
    >
      pack {source} · read-only
    </span>
  )
}
