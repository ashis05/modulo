import { api } from "../api";
import { ApiFailure } from "./errors";

export { api };

type ErrorBody = { error: string };

// Turns a typed `hc` call into its success body. Any non-2xx response is
// thrown as an ApiFailure carrying the API's `{ error, ... }` code, so
// TanStack Query sees one error type everywhere.
export async function unwrap<R extends Response>(
  call: Promise<R>,
): Promise<Exclude<Awaited<ReturnType<R["json"]>>, ErrorBody>> {
  const res = await call;
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    // Not JSON (a proxy error page, for instance).
  }
  if (!res.ok) {
    const obj = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
    throw new ApiFailure(res.status, typeof obj.error === "string" ? obj.error : "internal", obj);
  }
  return body as Exclude<Awaited<ReturnType<R["json"]>>, ErrorBody>;
}
