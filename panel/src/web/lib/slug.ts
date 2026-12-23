// Same rules as the server's slugSchema and slugify(), for the live preview.
// The API still validates; this only gives feedback while typing.
export const SLUG_MAX = 40;
export const SLUG_RE = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/;

export function slugify(name: string): string {
  return name
    .normalize("NFKD")
    .replace(/[̀-ͯ]/g, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, SLUG_MAX)
    .replace(/-+$/g, "");
}

export function slugError(slug: string): string | null {
  if (!slug) return "Enter a name, or type a slug.";
  if (slug.length > SLUG_MAX || !SLUG_RE.test(slug) || slug.includes("--")) {
    return "Use lowercase letters, digits and single hyphens, up to 40 characters.";
  }
  return null;
}
