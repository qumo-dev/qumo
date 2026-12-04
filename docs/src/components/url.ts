// A root path (/install/) as served under the site's base (/qumo on GitHub
// Pages); external URLs pass through.
export function url(path: string): string {
  if (!path.startsWith("/")) return path;
  return import.meta.env.BASE_URL.replace(/\/$/, "") + path;
}
