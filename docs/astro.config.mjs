// @ts-check
import { readFileSync } from "node:fs";
import { defineConfig } from "astro/config";
import starlight from "@astrojs/starlight";
import starlightLinksValidator from "starlight-links-validator";
import { satteri } from "@astrojs/markdown-satteri";
import baseLinks from "./src/plugins/base-links.mjs";

// The qumo documentation site, deployed to GitHub Pages under /qumo/ by
// .github/workflows/pages.yml. DOCS_SITE and DOCS_BASE move it elsewhere (a
// host that serves it at its root sets DOCS_BASE=/); pages link to each other
// as root paths (/install/), which src/plugins/base-links.mjs prefixes with the base.
const site = process.env.DOCS_SITE ?? "https://qumo-dev.github.io";
const base = process.env.DOCS_BASE ?? "/qumo";

// The old Hugo URLs (/docs/...). public/_redirects lists them for a host that
// reads it (Cloudflare Pages, Netlify); GitHub Pages does not, so the same
// list also becomes Astro redirects, static pages that forward the browser.
const redirects = Object.fromEntries(
  readFileSync(new URL("./public/_redirects", import.meta.url), "utf8")
    .split("\n")
    .map((line) => line.trim().split(/\s+/))
    .filter(([from, to]) => from?.startsWith("/") && to && !from.endsWith("/"))
    .map(([from, to]) => [from, (base === "/" ? "" : base) + to]),
);

export default defineConfig({
  site,
  base,
  redirects,
  markdown: { processor: satteri({ hastPlugins: [baseLinks(base)] }) },
  integrations: [
    starlight({
      title: "qumo",
      description:
        "A Media over QUIC (MoQ) relay with peer-based content discovery, in one binary.",
      customCss: ["./src/styles/custom.css"],
      components: {
        SocialIcons: "./src/components/SocialIcons.astro",
        Search: "./src/components/Search.astro",
      },
      editLink: { baseUrl: "https://github.com/qumo-dev/qumo/edit/main/docs/" },
      social: [
        { icon: "github", label: "GitHub", href: "https://github.com/qumo-dev/qumo" },
        // The qumo community server, shared with gomoqt.
        { icon: "discord", label: "Discord", href: "https://discord.gg/u25j99S9cZ" },
      ],
      // A broken internal link or anchor fails the build.
      plugins: [starlightLinksValidator()],
      // Getting started, then one group per job: running relays, access
      // control, media in and out, then the reference and the external links.
      // Groups other than the current page's start collapsed.
      sidebar: [
        {
          label: "Getting Started",
          items: ["overview", "install", "playground"],
        },
        {
          label: "Running relays",
          collapsed: true,
          items: ["relay", "peers", "tls", "observability", "loadgen", "dns"],
        },
        {
          label: "Access control",
          collapsed: true,
          items: ["auth", "tokens", "usage"],
        },
        {
          label: "Media in and out",
          collapsed: true,
          items: ["ingest", "hls", "abr", "funnel"],
        },
        {
          label: "Reference",
          collapsed: true,
          items: ["configuration"],
        },
        // Always shown at the bottom, under a rule; Sponsor is in the header.
        {
          label: "GitHub releases ↗",
          link: "https://github.com/qumo-dev/qumo/releases",
          attrs: { class: "sidebar-external first" },
        },
        {
          label: "pkg.go.dev ↗",
          link: "https://pkg.go.dev/github.com/qumo-dev/qumo",
          attrs: { class: "sidebar-external" },
        },
        {
          label: "gomoqt ↗",
          link: "https://github.com/qumo-dev/gomoqt",
          attrs: { class: "sidebar-external" },
        },
        {
          label: "MoQ Lite spec ↗",
          link: "https://www.ietf.org/archive/id/draft-lcurley-moq-lite-06.html",
          attrs: { class: "sidebar-external" },
        },
      ],
      // Shell commands render without the terminal window frame, as on Hono.
      expressiveCode: {
        defaultProps: { overridesByLang: { "sh,bash,shell": { frame: "none" } } },
      },
    }),
  ],
});
