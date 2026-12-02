import { build } from "esbuild";
import { copyFile, readFile, readdir, writeFile } from "node:fs/promises";

const output = "../cmd/releaser/views";
const { metafile } = await build({
  entryPoints: ["widget.js"],
  bundle: true,
  minify: true,
  format: "iife",
  outfile: output + "/widget.min.js",
  metafile: true,
});
const packages = new Set(
  Object.keys(metafile.inputs).flatMap((file) => {
    const match = file.match(/^node_modules\/((?:@[^/]+\/)?[^/]+)\//);
    return match ? [match[1]] : [];
  }),
);
const notices = [];
for (const name of [...packages].sort()) {
  const directory = "node_modules/" + name;
  const file = (await readdir(directory)).find((entry) =>
    /^licen[cs]e(\.|$)/i.test(entry),
  );
  if (!file) throw new Error("Missing license for " + name);
  const license = await readFile(directory + "/" + file, "utf8");
  notices.push(name + "\n\n" + license.replace(/[ \t]+$/gm, ""));
}
await writeFile(output + "/widget.LICENSE", notices.join("\n\n"));
await copyFile(
  "node_modules/htmx.org/dist/htmx.min.js",
  output + "/htmx.min.js",
);
await copyFile("node_modules/htmx.org/LICENSE", output + "/htmx.LICENSE");
