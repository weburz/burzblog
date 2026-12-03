<script setup lang="ts">
import { ref } from "vue";
import { lastAtMost, lineAt } from "../utils/blocks";
import { caretScroll } from "../utils/caret";
import {
  codeBlock,
  continueList,
  horizontalRule,
  image,
  indentList,
  insertPlaceholders,
  keepIndent,
  link,
  prefixLines,
  replacePlaceholder,
  table,
  taskPrefix,
  uploadPlaceholder,
  wrap,
  type Edit,
} from "../utils/markdown";
import { markdownFor, pastedUploads, uploadable } from "../utils/media";

const model = defineModel<string>({ required: true });
const props = defineProps<{ readonly?: boolean }>();
// The line the caret is on, so a split preview can follow it.
const emit = defineEmits<{ caret: [line: number] }>();
const area = ref<HTMLTextAreaElement | null>(null);
const toast = useToast();
const media = useUploadedMedia();
const dragging = ref(false);
const imageOpen = ref(false);
// The selection when the image dialog opened; the dialog takes focus away.
const imageRange = ref({ start: 0, end: 0, text: "" });

// Apply an edit through insertText so the browser's undo history keeps it.
const apply = (edit: Edit) => {
  const el = area.value;
  if (!el) return;
  const old = el.value;
  let head = 0;
  while (head < old.length && head < edit.text.length && old[head] === edit.text[head])
    head++;
  let tail = 0;
  while (
    tail < old.length - head &&
    tail < edit.text.length - head &&
    old[old.length - 1 - tail] === edit.text[edit.text.length - 1 - tail]
  )
    tail++;
  el.focus();
  el.setSelectionRange(head, old.length - tail);
  const inserted = edit.text.slice(head, edit.text.length - tail);
  const ok = inserted
    ? document.execCommand("insertText", false, inserted)
    : document.execCommand("delete");
  if (!ok || el.value !== edit.text) {
    el.value = edit.text;
  }
  model.value = el.value;
  el.setSelectionRange(edit.start, edit.end);
};

const run = (kind: string) => {
  const el = area.value;
  if (!el) return;
  const { value, selectionStart: s, selectionEnd: e } = el;
  if (kind === "image") {
    imageRange.value = { start: s, end: e, text: value.slice(s, e) };
    imageOpen.value = true;
    return;
  }
  const edits: Record<string, () => Edit> = {
    bold: () => wrap(value, s, e, "**"),
    italic: () => wrap(value, s, e, "_"),
    code: () => wrap(value, s, e, "`"),
    h2: () => prefixLines(value, s, e, "## "),
    h3: () => prefixLines(value, s, e, "### "),
    quote: () => prefixLines(value, s, e, "> "),
    bullets: () => prefixLines(value, s, e, "- "),
    numbers: () => prefixLines(value, s, e, "1. "),
    tasks: () => prefixLines(value, s, e, taskPrefix),
    table: () => table(value, s, e),
    rule: () => horizontalRule(value, s, e),
    link: () => link(value, s, e),
    block: () => codeBlock(value, s, e),
  };
  apply(edits[kind]!());
};

const insertImage = (alt: string, url: string) => {
  const el = area.value;
  if (!el) return;
  const { start, end } = imageRange.value;
  apply(image(el.value, start, end, alt, url));
};

// Enter continues a list, quote or code indent and Tab indents a list item. Outside a list both keep
// their normal behaviour, so Tab still moves focus out of the editor.
const listKey = (event: KeyboardEvent): boolean => {
  const el = area.value;
  if (!el || props.readonly || event.isComposing) return false;
  if (event.metaKey || event.ctrlKey || event.altKey) return false;
  const { value, selectionStart: s, selectionEnd: e } = el;
  let edit: Edit | null = null;
  if (event.key === "Enter" && !event.shiftKey)
    edit = continueList(value, s, e) ?? keepIndent(value, s, e);
  else if (event.key === "Tab") edit = indentList(value, s, e, event.shiftKey);
  if (!edit) return false;
  event.preventDefault();
  apply(edit);
  return true;
};

// The body grows with its text and the page scrolls, so the browser only
// brings the caret to the very edge. Keep it off the bottom edge and out from
// under the sticky toolbar while writing.
const mirrored = [
  "boxSizing",
  "width",
  "fontFamily",
  "fontSize",
  "fontWeight",
  "lineHeight",
  "letterSpacing",
  "tabSize",
  "paddingTop",
  "paddingRight",
  "paddingBottom",
  "paddingLeft",
] as const;
// Past this many characters the body is far taller than its minimum height.
const longText = 20_000;

// mirror is a hidden copy of the body to measure text layout in.
const mirror = (style: CSSStyleDeclaration) => {
  const ghost = document.createElement("div");
  for (const name of mirrored) ghost.style[name] = style[name];
  Object.assign(ghost.style, {
    position: "absolute",
    visibility: "hidden",
    whiteSpace: "pre-wrap",
    overflowWrap: "break-word",
  });
  return ghost;
};

// caretTop measures where the caret's line starts by laying out the text
// before it in a hidden copy of the body.
const caretTop = (el: HTMLTextAreaElement, style: CSSStyleDeclaration) => {
  const ghost = mirror(style);
  ghost.textContent = el.value.slice(0, el.selectionStart);
  const marker = document.createElement("span");
  marker.textContent = "\u200b";
  ghost.append(marker);
  el.parentElement!.append(ghost);
  const top = el.getBoundingClientRect().top + marker.offsetTop;
  ghost.remove();
  return top;
};

const keepCaretVisible = () => {
  const el = area.value;
  const pane = el?.closest<HTMLElement>(".write-pane");
  if (!el || !pane || el.selectionStart !== el.selectionEnd) return;
  const style = getComputedStyle(el);
  const line = Number.parseFloat(style.lineHeight) || 24;
  const top =
    el.selectionStart === el.value.length && el.value.length > longText
      ? // Writing at the end of a long post: the body is taller than its
        // minimum height, so the caret sits on its last line. Skip the mirror,
        // which costs a layout of the whole text on every key.
        el.getBoundingClientRect().bottom - Number.parseFloat(style.paddingBottom) - line
      : caretTop(el, style);
  const view = pane.getBoundingClientRect();
  const tools = el.parentElement!.querySelector(".md-tools")?.getBoundingClientRect();
  const margin = Math.min(120, view.height / 4);
  const delta = caretScroll(
    top,
    top + line,
    Math.max(view.top, tools?.bottom ?? 0) - margin + 24,
    view.bottom,
    margin,
  );
  if (delta) pane.scrollTop += delta;
};

const reportCaret = () => {
  const el = area.value;
  if (el) emit("caret", lineAt(el.value, el.selectionStart));
};

const typed = () => {
  keepCaretVisible();
  reportCaret();
};

// Past this many characters, laying out every line on each scroll costs too
// much; the preview falls back to following the scroll ratio.
const mappableText = 100_000;

// lineAtY is the line shown at a viewport height, found by laying out each
// line in a hidden copy of the body.
const lineAtY = (y: number): number | undefined => {
  const el = area.value;
  if (!el || el.value.length > mappableText) return undefined;
  const ghost = mirror(getComputedStyle(el));
  for (const text of el.value.split("\n")) {
    const row = document.createElement("div");
    row.textContent = text || "​";
    ghost.append(row);
  }
  el.parentElement!.append(ghost);
  const tops = Array.from(ghost.children, (row) => (row as HTMLElement).offsetTop);
  ghost.remove();
  return Math.max(lastAtMost(tops, y - el.getBoundingClientRect().top), 0) + 1;
};

const keydown = (event: KeyboardEvent) => {
  if (listKey(event)) return;
  if (!(event.metaKey || event.ctrlKey) || event.altKey) return;
  const key = event.key.toLowerCase();
  const map: Record<string, string> = { b: "bold", i: "italic", k: "link", e: "code" };
  if (map[key] && !event.shiftKey) {
    event.preventDefault();
    run(map[key]);
  }
};

const navigated = (event: KeyboardEvent) => {
  if (/^(Arrow|Page|Home|End)/.test(event.key)) keepCaretVisible();
  reportCaret();
};

// Files pasted or dropped into the body are uploaded and linked where the
// caret is. Each gets a placeholder at once, so the writer can keep typing;
// the placeholder becomes the image (or link, for a PDF) when its upload is
// done, and goes away with a message when it is not.
let uploadId = 0;
const addFiles = async (files: ArrayLike<File> | null | undefined) => {
  const el = area.value;
  const picked = uploadable(files);
  if (!el || props.readonly || !picked.length) return;
  const placeholders = picked.map((file) => uploadPlaceholder(file.name, ++uploadId));
  apply(insertPlaceholders(el.value, el.selectionStart, el.selectionEnd, placeholders));
  for (const [i, file] of picked.entries()) {
    const placeholder = placeholders[i]!;
    const [item] = await media.upload([file]);
    const failure = media.failures.value[0];
    // The file's name stands in as alt text until the writer puts a real
    // description there; the upload itself is stored without one.
    const stem = file.name.replace(/\.[^.]+$/, "");
    const edit = replacePlaceholder(
      el.value,
      placeholder,
      item ? markdownFor({ ...item, alt: item.alt || stem }) : "",
      el.selectionStart,
      el.selectionEnd,
    );
    if (edit) apply(edit);
    if (!item)
      toast.add({
        title: "Could not upload",
        description: failure ?? file.name,
        color: "error",
      });
  }
};
const drop = (event: DragEvent) => {
  dragging.value = false;
  if (!event.dataTransfer?.files.length) return;
  event.preventDefault();
  void addFiles(event.dataTransfer.files);
};

// Pasting a link over selected words turns them into a Markdown link; pasting
// an image (a screenshot, say) uploads it. A paste of cells or a Word excerpt
// carries a picture of its text too; the text goes in and the picture is left.
const paste = (event: ClipboardEvent) => {
  const el = area.value;
  const text = event.clipboardData?.getData("text/plain")?.trim() ?? "";
  if (event.clipboardData?.files.length) {
    const files = pastedUploads(event.clipboardData.files, text);
    if (files.length) {
      event.preventDefault();
      void addFiles(files);
    }
    return;
  }
  if (!el || el.selectionStart === el.selectionEnd || !/^https?:\/\/\S+$/.test(text))
    return;
  event.preventDefault();
  const { value, selectionStart: s, selectionEnd: e } = el;
  const label = value.slice(s, e);
  const inserted = `[${label}](${text})`;
  apply({
    text: value.slice(0, s) + inserted + value.slice(e),
    start: s + inserted.length,
    end: s + inserted.length,
  });
};

const tools = [
  { kind: "h2", icon: "i-lucide-heading-2", label: "Heading" },
  { kind: "h3", icon: "i-lucide-heading-3", label: "Subheading" },
  { kind: "bold", icon: "i-lucide-bold", label: "Bold", keys: ["meta", "b"] },
  { kind: "italic", icon: "i-lucide-italic", label: "Italic", keys: ["meta", "i"] },
  { kind: "link", icon: "i-lucide-link", label: "Link", keys: ["meta", "k"] },
  { kind: "image", icon: "i-lucide-image", label: "Image" },
  { kind: "quote", icon: "i-lucide-text-quote", label: "Quote" },
  { kind: "bullets", icon: "i-lucide-list", label: "Bulleted list" },
  { kind: "numbers", icon: "i-lucide-list-ordered", label: "Numbered list" },
  { kind: "tasks", icon: "i-lucide-list-checks", label: "Task list" },
  { kind: "code", icon: "i-lucide-code", label: "Inline code", keys: ["meta", "e"] },
  { kind: "block", icon: "i-lucide-square-code", label: "Code block" },
  { kind: "table", icon: "i-lucide-table", label: "Table" },
  { kind: "rule", icon: "i-lucide-separator-horizontal", label: "Horizontal rule" },
];

// The cursor goes to the very start of the body, not to the end of the text
// where the browser leaves it once the page has filled the body in.
const focusStart = () => {
  area.value?.focus({ preventScroll: true });
  area.value?.setSelectionRange(0, 0);
};

defineExpose({ focus: () => area.value?.focus(), focusStart, lineAtY, element: area });
</script>

<template>
  <div class="md-editor">
    <div v-if="!readonly" class="md-tools" role="toolbar" aria-label="Formatting">
      <UTooltip
        v-for="tool in tools"
        :key="tool.kind"
        :text="tool.label"
        :kbds="tool.keys"
      >
        <UButton
          :icon="tool.icon"
          color="neutral"
          variant="ghost"
          size="sm"
          :aria-label="tool.label"
          @mousedown.prevent
          @click="run(tool.kind)"
        />
      </UTooltip>
    </div>
    <textarea
      id="post-body"
      ref="area"
      v-model="model"
      class="md-source"
      :class="{ 'is-dragging': dragging }"
      aria-label="Post body in Markdown"
      placeholder="Write in Markdown. # for headings, **bold**, [links](https://…), or drop images here"
      spellcheck="true"
      :readonly="readonly"
      @keydown="keydown"
      @input="typed"
      @click="reportCaret"
      @keyup="navigated"
      @paste="paste"
      @dragenter="
        dragging = !readonly && Boolean($event.dataTransfer?.types.includes('Files'))
      "
      @dragover.prevent
      @dragleave="dragging = false"
      @drop="drop"
    />
    <ImageDialog
      v-model:open="imageOpen"
      :selected="imageRange.text"
      @insert="insertImage"
    />
  </div>
</template>
