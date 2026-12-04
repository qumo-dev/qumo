// Pages link to each other as root paths (/install/), as if the site were
// served at the root of its host. This Sätteri HAST plugin prefixes those
// links with the site's base (/qumo on GitHub Pages), so the content does not
// change when the site moves. Links that already carry the base, and
// protocol-relative ones, are left alone.
export default function baseLinks(base) {
  const prefix = base.replace(/\/$/, "");
  return {
    name: "qumo-base-links",
    element: {
      filter: ["a"],
      visit(node, ctx) {
        const href = node.properties?.href;
        if (
          prefix === "" ||
          typeof href !== "string" ||
          !href.startsWith("/") ||
          href.startsWith("//") ||
          href === prefix ||
          href.startsWith(prefix + "/")
        ) {
          return;
        }
        ctx.setProperty(node, "href", prefix + href);
      },
    },
  };
}
