import type { MiddlewareHandler } from "hono";

// Request log: method, path, status, time. Never the query string (the OAuth
// callback carries `code` and `state` there), never headers (cookies,
// authorization), never bodies. Tokens and secret
// values must never reach a log.
export const requestLog: MiddlewareHandler = async (c, next) => {
  const start = performance.now();
  await next();
  const ms = Math.round(performance.now() - start);
  console.log(`${c.req.method} ${c.req.path} ${c.res.status} ${ms}ms`);
};

// For logging errors without leaking secrets: message and stack only.
export function errorText(e: unknown): string {
  if (e instanceof Error) return e.stack ?? e.message;
  return String(e);
}
