import { expect, test } from "@playwright/test";
import { createNote, editor, loginIfNeeded } from "./helpers/editor-list-helpers";

test("italic text containing a bold quotation survives reload and another edit", async ({
  page,
}) => {
  await loginIfNeeded(page);
  await createNote(page, "Italic");
  const title = await page.locator(".note-title-input").inputValue();
  await expect(page.getByText(title, { exact: true })).toBeVisible();

  const ed = editor(page);
  await ed.click();
  await page.keyboard.press("ControlOrMeta+i");
  await page.keyboard.insertText("Intro ");
  await page.keyboard.press("ControlOrMeta+b");
  await page.keyboard.insertText("“quote”");
  await page.keyboard.press("ControlOrMeta+b");
  await page.keyboard.insertText(", slut.");

  const stored = () =>
    page.evaluate(async (title) => {
      const response = await fetch(`/client-api/notes/${encodeURIComponent(title)}`);
      return (await response.json()).content;
    }, title);

  const markdown = "*Intro **“quote”**, slut.*";
  await expect.poll(stored).toBe(markdown);
  await page.reload();
  const paragraph = ed.locator("p").first();
  await expect(paragraph).toHaveText("Intro “quote”, slut.");
  await expect(paragraph.locator("em")).toHaveText(["Intro", "“quote”", ", slut."]);
  await expect(paragraph.locator("strong em")).toHaveText("“quote”");

  await paragraph.click();
  await page.keyboard.press("End");
  await page.keyboard.press("ArrowLeft");
  await page.keyboard.insertText(" igen");
  await expect.poll(stored).toBe("*Intro **“quote”**, slut igen.*");
});

test("Markdown mode keeps nested emphasis separate from escaped stars and code", async ({
  page,
}) => {
  await loginIfNeeded(page);
  await createNote(page, "Emphasis");
  const toggle = page.getByTitle("Toggle between markdown and WYSIWYG");
  await toggle.click();
  const markdown = [
    "- [ ] _Intro __“bold”__, end._",
    "- [ ] *Intro (**quote!**), slut.*",
    "",
    "**~~a *b!*\\_~~*\\_***",
    "",
    "\\*literal\\* and `*code*` and ***both***",
    "",
    "Footnote (*) **Important!**; *see below**",
    "",
    "**a***_ **!**.*",
  ].join("\n");
  await page.locator(".plain-wrap textarea").fill(markdown);
  await toggle.click();

  const ed = editor(page);
  const tasks = ed.locator("li");
  await expect(tasks.first().locator("em")).toHaveText(["Intro", "“bold”", ", end."]);
  await expect(tasks.last().locator("em")).toHaveText(["Intro (", "quote!", "), slut."]);
  const paragraphs = ed.locator(":scope > p");
  await expect(paragraphs.first().locator("strong")).toHaveText("a b!__");
  await expect(paragraphs.nth(1)).toHaveText("*literal* and *code* and both");
  await expect(paragraphs.nth(1).locator("strong em")).toHaveText("both");
  await expect(ed.locator("code")).toHaveText("*code*");
  await expect(paragraphs.nth(2)).toHaveText("Footnote (*) Important!; see below*");
  await expect(paragraphs.last()).toHaveText("a*_ !.*");
  await toggle.click();
  await expect(page.locator(".plain-wrap textarea")).toHaveValue(markdown);
});
