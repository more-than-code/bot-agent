// Proves the path map (.github/path-gates.json) against this repo's code: a file a check reads never
// skips that check. The classifier is product-kit's, downloaded at the commit checks.yml pins, so
// this repo keeps no copy of it. Run from the repository root: node --test scripts/path-map.test.mjs
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { pathToFileURL } from 'node:url';

const workflow = fs.readFileSync('.github/workflows/checks.yml', 'utf8');
const pin = workflow.match(/actions\/path-gates@([0-9a-f]{40})/)[1];
const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'path-map-'));
const kit = path.join(dir, 'path-gates.mjs');
execFileSync('curl', ['-fsSL', '--retry', '3', '--max-time', '60', '-o', kit,
  `https://raw.githubusercontent.com/more-than-code/product-kit/${pin}/actions/path-gates/index.mjs`]);
const { classify } = await import(pathToFileURL(kit));
fs.rmSync(dir, { recursive: true });

const map = JSON.parse(fs.readFileSync('.github/path-gates.json', 'utf8'));
const wronglySkips = (check, files) => files.filter((file) => classify(map, [file]).skip.includes(check));

// The Go and embedded files of this repo's packages that pkg and its tests are built from.
function goFiles(pkg) {
  const each = ['GoFiles', 'TestGoFiles', 'XTestGoFiles', 'EmbedFiles'].map((list) => `{{range .${list}}}{{$d}}/{{.}}{{"\\n"}}{{end}}`).join('');
  const format = `{{if .Module}}{{if .Module.Main}}{{$d := .Dir}}${each}{{end}}{{end}}`;
  const out = execFileSync('go', ['list', '-deps', '-test', '-f', format, pkg], { encoding: 'utf8', maxBuffer: 1 << 28 });
  const root = fs.realpathSync('.');
  // The generated test main lives in Go's cache, outside the repo.
  const files = out.split('\n').filter(Boolean).map((file) => path.relative(root, file)).filter((file) => !file.startsWith('..'));
  assert.ok(files.length > 50, `go list ${pkg} found ${files.length} files`);
  return [...new Set(files)];
}

// The cross builds are the gate for the root helper.
test('no file bot-agent-runner is built from skips cross', () => {
  assert.deepEqual(wronglySkips('cross', goFiles('./cmd/bot-agent-runner/')), []);
});
