# Bunny Edge Scripting examples

Standalone [Edge Scripts](https://docs.bunny.net/scripting) that run on bunny.net's edge with no origin server.

| Example | What it is |
| --- | --- |
| [`hono`](hono) | Hono API |
| [`elysia`](elysia) | Elysia API |
| [`h3`](h3) | h3 API |
| [`itty-router`](itty-router) | itty-router API |
| [`express`](express) | Express app |
| [`mcp-edge-scripts`](mcp-edge-scripts) | MCP server for managing Edge Scripts |

## Templates

Starting points for new Edge Scripts, each with its own CI and deploy workflow under `.github/`. They use Deno and `pnpm`, so see each README to run one.

| Template | What it is |
| --- | --- |
| [`empty`](empty) | Empty script, standalone or middleware |
| [`return-json`](return-json) | Returns JSON |
| [`hono-pet-store`](hono-pet-store) | Hono pet store API |
| [`wasm-application`](wasm-application) | WASM application |
| [`database-script`](database-script) | CRUD API backed by Bunny Database |
| [`simple-middleware`](simple-middleware) | Basic middleware |
| [`feature-flag-middleware`](feature-flag-middleware) | Feature flag middleware |
| [`user-agent-middleware`](user-agent-middleware) | User agent middleware |

## Run locally

```bash
cd scripting/hono
npm install
npm run dev
```

## Deploy

With the [bunny CLI](https://docs.bunny.net/cli):

```bash
bunny scripts create my-hono-api --type standalone
npm run deploy
```
