// Runs the Worker project in argv[2] on port argv[3], with the site at argv[4].
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { Miniflare } from 'miniflare';

const [project, port, site] = process.argv.slice(2);
const config = JSON.parse(readFileSync(join(project, 'wrangler.jsonc'), 'utf8'));
new Miniflare({
  host: '127.0.0.1', port: +port,
  cf: false, // would look up where this computer is
  modules: true, scriptPath: join(project, config.main), modulesRoot: project,
  compatibilityDate: config.compatibility_date,
  bindings: config.vars,
  kvNamespaces: config.kv_namespaces.map((n) => n.binding),
  outboundService: { external: { address: site, http: {} } },
});
