// Run the shipped controls in Chromium with synthetic text and no native bindings.
const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { after, before, test } = require("node:test");
const { chromium } = require("playwright-core");

const tray = join(__dirname, "../../cmd/savecraft-tray");
function dialog(name) {
  return readFileSync(join(tray, "windows", name + ".html"), "utf8")
    .replace("{{styles}}", readFileSync(join(tray, "windows/base.css"), "utf8"))
    .replaceAll(/{{file:([^}]+)}}/g, (_, path) => readFileSync(join(tray, path), "base64"))
    .replace("{{text}}", "ABC-123");
}

let browser;
before(async () => {
  browser = await chromium.launch(process.env.CHROME_PATH
    ? { executablePath: process.env.CHROME_PATH }
    : { channel: "chrome" });
});
after(async () => browser?.close());

for (const reducedMotion of ["reduce", "no-preference"]) {
  test("pairing animation with " + reducedMotion, async (t) => {
    const page = await browser.newPage({ reducedMotion, offline: true });
    t.after(() => page.close());
    await page.evaluate(() => {
      window.playCalls = 0;
      HTMLMediaElement.prototype.play = async () => { window.playCalls++; };
    });
    await page.setContent(dialog("pair"));
    const video = await page.locator("video").evaluate((element) => ({
      visible: !document.hidden && element.clientHeight > 0,
      poster: element.poster.startsWith("data:image/webp;base64,"),
      source: element.getAttribute("src"),
      plays: window.playCalls,
    }));
    assert.ok(video.visible && video.poster);
    if (reducedMotion === "reduce") {
      assert.ok(video.source === null, "reduced motion must leave the video source unset");
      assert.equal(video.plays, 0);
    } else {
      assert.ok(video.source?.startsWith("data:video/webm;base64,"));
      assert.equal(video.plays, 1);
    }
  });
}

test("Enter cancels diagnostics and only Copy approves", async (t) => {
  const page = await browser.newPage({ offline: true });
  t.after(() => page.close());
  await page.evaluate(() => {
    window.choices = [];
    window.finish = (approved) => window.choices.push(approved);
  });
  await page.setContent(dialog("diagnostics"));
  const focused = page.locator("button:focus");
  assert.equal(await focused.innerText({ timeout: 5000 }), "Cancel");
  await page.keyboard.press("Enter");
  assert.deepEqual(await page.evaluate(() => window.choices), [false]);
  await page.getByRole("button", { name: "Copy to clipboard" }).click();
  assert.deepEqual(await page.evaluate(() => window.choices), [false, true]);
});
