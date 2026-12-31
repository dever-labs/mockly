/**
 * The first of a page's failed requests, as the API explained it (e.g. the
 * 409 for an attempt to change an entry of a pack). Renders nothing when
 * every request succeeded.
 */
export function ErrorText({ errors }: { errors: Array<Error | null | undefined> }) {
  const error = errors.find(Boolean)
  if (!error) return null
  return <p role="alert" className="text-xs text-red-400 mb-3">{error.message}</p>
}
