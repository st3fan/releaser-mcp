import { App } from "@modelcontextprotocol/ext-apps";

const app = new App({ name: "Release Controller", version: "1" }, {});
const view = document.querySelector("#view");
const notice = document.querySelector("#notice");
let timer;
let busy = false;
let previousHtml;

function show(result) {
  if (result.isError)
    throw new Error(result.content?.[0]?.text || "Release request failed.");
  const html = result._meta?.reviewHtml;
  if (!html) throw new Error("The controller did not return a release view.");
  if (html !== previousHtml) view.innerHTML = html; // Escaped by the controller's html/template.
  previousHtml = html;
  view
    .querySelectorAll("button")
    .forEach((button) => (button.disabled = false));
  notice.textContent = "";
  clearTimeout(timer);
  if (
    ["pending_confirmation", "queued", "building", "publishing"].includes(
      view.firstElementChild.dataset.status,
    )
  ) {
    timer = setTimeout(() => call("get"), 3000);
  }
}

async function call(action) {
  if (busy) return;
  clearTimeout(timer);
  busy = true;
  const { project, id } = view.firstElementChild.dataset;
  view.querySelectorAll("button").forEach((button) => (button.disabled = true));
  try {
    show(
      await app.callServerTool({
        name: "release." + action,
        arguments: { project, id },
      }),
    );
  } catch (error) {
    notice.textContent = error.message;
    // A lost response may follow a successful action. Refresh before allowing another.
    timer = setTimeout(() => call("get"), 5000);
  } finally {
    busy = false;
  }
}

view.addEventListener("submit", (event) => {
  event.preventDefault();
  const action = event.submitter?.dataset.action;
  if (action === "confirm" || action === "cancel") call(action);
});
app.ontoolresult = (result) => {
  try {
    show(result);
  } catch (error) {
    notice.textContent = error.message;
  }
};
app.connect().catch((error) => (notice.textContent = error.message));
