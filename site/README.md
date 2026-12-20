# FuseOne API Gateway site

The landing page, served as static files from `public/` on Cloudflare Workers.

```bash
npx wrangler dev      # preview on http://localhost:8787
npx wrangler deploy   # deploy to Cloudflare
```

To deploy from Git instead, connect this repository in Cloudflare Workers Builds with `site` as the root directory and `npx wrangler deploy` as the deploy command.

The documentation lives in its own site (`fuseone-api-gateway-docs`). Links point to `https://docs.gateway.fuseone.io`; change them in `public/index.html` if the docs move.
