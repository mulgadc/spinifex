# Spinifex UI

Full-stack application for managing Spinifex AWS compatible products (EC2, S3)

## Development Setup

Note: This is not needed for actually building spinifex-ui and running it. We commit the assets so that when you build spinifex, it will include spinifex-ui without you needing to install node and build frontend from source.

1. **Install Node.js using nvm**

This project uses the Node.js version pinned in `frontend/.nvmrc`.

   ```sh
   cd frontend
   # Install nvm if you don't have it
   curl -o- https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.8/install.sh | bash

   # Restart source nvm
   \. "$HOME/.nvm/nvm.sh"

   # Install and use the project's Node.js version
   nvm install
   nvm use
   ```

The `.nvmrc` file in the project root ensures you use the correct Node.js version. Run `nvm use` whenever you enter this directory.

2. **Enable Corepack**

   ```sh
   corepack enable
   ```

3. **Install Dependencies**

   ```sh
   pnpm install
   ```

4. **Install Agent Browser**
   ```sh
   npm install -g agent-browser
   agent-browser install
   ```

5. **Accept Certs In Browser**

If you have added the CA to your machine you do not need to do this. But if you are sshd into a spinifex machine and want to view the ui, go to [https://localhost:9999](https://localhost:9999) and [https://localhost:8443](https://localhost:8443) and accept the certificates

6. **Launch Server**

For development use:

   ```sh
   cd frontend
   pnpm dev
   ```

Vite serves the UI from `src/` and forwards `/api`, `/proxy` and `/branding` to the console on `https://localhost:3000`, so the dev UI acts on the live cluster.
The forwarder trusts the cluster CA at `/etc/spinifex/ca.pem`; set `SPINIFEX_CA` to use another path.

## Beta: Migrate from AWS

Every build holds the **Migrate from AWS** area, as a chunk that loads only when a migration route opens.
Connect, Discover and Migrate call the gateway: they read the customer's AWS account and create Spinifex resources.
The area carries a **Beta** badge on its nav entry and its page title.

One node setting turns on the API, the copy executor and the console area:

```toml
[nodes.<node>.migration]
enabled = true
```

The setting is `false` by default and is for lab clusters only, because the API does not yet meet every condition for tenant use.
Set it on every node of the cluster, then restart `spinifex-ui`, awsgw and the daemon on each node, because each reads it at start.
The console reads it from the node that serves it, through the `migrationEnabled` field of `GET /api/config`.
With the setting off, the sidebar has no migration entry, a direct link to `/migrate` shows a page that says migration is not turned on, and the console loads no migration code and calls no migration action.
`connect_template_url` in the same section is the `https` URL of the hosted connection template. When it is empty, Connect offers the template as a download and shows no quick-create link.

The dev server shows the area when the console it forwards `/api/config` to has the setting on.

## Branding route

The console proxies `/branding/<name>` to the gateway's public `/console/branding/<name>` route, for `branding.json`, `branding.css`, `logo`, `logo-dark` and `favicon` only.
It allows GET and HEAD, strips `Authorization` and `Cookie`, and answers 502 when the gateway takes more than 2 seconds.
The gateway serves the record from memory, so the route needs no NATS access here.

## UI conventions

Every page is built from the design system in `docs/ui/design-system.md`: tokens, primitives, the list-and-panel layout, and the create-flow rules.
Under `vite dev`, the `/design` route renders all of it in both themes, and a unit test fails when a shared component is missing from it.
