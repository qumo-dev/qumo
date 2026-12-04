# Documentation

- **The documentation site** (https://qumo-dev.github.io/qumo/) is the Astro
  Starlight project in this directory: pages in `src/content/docs/`, the home
  and overview layouts and figures in `src/components/`, the installers and
  old-URL redirects in `public/`. Build it with Node:

  ```sh
  npm ci
  npm run build     # fails on a broken internal link or anchor
  npx astro preview
  ```

  `.github/workflows/pages.yml` deploys it to GitHub Pages under `/qumo/`;
  `DOCS_SITE` and `DOCS_BASE` move it elsewhere (see `astro.config.mjs`).
- `perf/`: internal performance notes, not published.
