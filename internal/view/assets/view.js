const refresh = document.getElementById("refresh");
if (refresh) {
  const freshness = document.getElementById("freshness");
  let lastSuccess = Date.now();
  let busy = false;
  let failed = false;

  async function update() {
    if (busy) return;
    busy = true;
    refresh.disabled = true;
    try {
      const response = await fetch(location.pathname, {cache: "no-store", credentials: "same-origin"});
      if (!response.ok) throw Error("Job lookup failed");
      const page = new DOMParser().parseFromString(await response.text(), "text/html");
      const observations = page.querySelector("#observations, #overview");
      if (!observations) throw Error("Job evidence unavailable");
      for (const selector of ["#observations", ".status", "#overview", "#explanation", "#sizing", "#placement"]) {
        const current = document.querySelector(selector);
        const next = page.querySelector(selector);
        if (current && next && !current.contains(document.activeElement)) {
          if(selector==="#sizing"){
            const details=current.querySelector("details");
            if(details && next.querySelector("details"))next.querySelector("details").open=details.open;
          }
          current.replaceWith(next);
        }
      }
      const details = document.getElementById("execution");
      const freshDetails = page.getElementById("execution");
      if (details && freshDetails && !details.contains(document.activeElement)) {
        freshDetails.open = details.open;
        details.replaceWith(freshDetails);
      }
      lastSuccess = Date.now();
      failed = false;
      freshness.textContent = "Updated just now.";
    } catch {
      failed = true;
      const stale = Date.now() - lastSuccess > 30000;
      freshness.textContent = stale ? "Stale observations · refresh failed." : "Refresh failed · showing last observation.";
    } finally {
      busy = false;
      refresh.disabled = false;
    }
  }

  setInterval(() => {
    if ((failed || busy) && Date.now() - lastSuccess > 30000) {
      freshness.textContent = "Stale observations · showing last successful observation.";
      for (const link of document.querySelectorAll("[data-fresh-action]")) {
        link.removeAttribute("href");
        link.setAttribute("aria-disabled","true");
      }
    }
  }, 1000);
  refresh.addEventListener("click", update);
  setInterval(() => {
    if (!document.hidden) update();
  }, 4000);
}

for (const button of document.querySelectorAll("[data-copy]")) {
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(document.getElementById(button.dataset.copy).textContent);
      button.textContent = "Copied";
    } catch {
      button.textContent = "Select the configuration above to copy";
    }
  });
}

const testConnection = document.getElementById("connection-test");
if (testConnection) {
  const result = document.getElementById("connection-result");
  testConnection.addEventListener("click", async () => {
    testConnection.disabled = true;
    result.hidden = false;
    result.textContent = "Checking installation access…";
    try {
      const response = await fetch("/v1/doctor", {cache: "no-store", credentials: "same-origin"});
      if (!response.ok) throw Error("Connection failed");
      const data = await response.json();
      result.textContent = JSON.stringify(data, null, 2);
    } catch {
      result.textContent = "Connection failed. Check your Google identity and installation.";
    } finally {
      testConnection.disabled = false;
    }
  });
}

const form = document.getElementById("operation-form");
if (form) {
  const kind = document.getElementById("op-kind");
  const target = document.getElementById("op-target");
  const limit = document.getElementById("op-limit");
  const duration = document.getElementById("op-duration");
  const generation = document.getElementById("op-generation");
  const size = document.getElementById("op-size");
  const message = document.getElementById("operation-message");
  const review = document.getElementById("operation-review");
  const reviewMessage = document.getElementById("review-message");
  const confirm = document.getElementById("operation-confirmation");
  const commit = document.getElementById("commit-button");
  const previewButton = document.getElementById("preview-button");
  const result = document.getElementById("operation-result");
  let intent, retryKey, busy = false;
  const fields = (group, enabled) => {
    group.hidden = !enabled;
    for (const input of group.querySelectorAll("input,select")) {
      input.disabled = !enabled;
      input.required = enabled;
    }
  };
  const discard = () => {
    intent = undefined;
    retryKey = undefined;
    review.hidden = true;
    reviewMessage.textContent = "";
    confirm.checked = false;
    commit.disabled = true;
  };
  const change = () => {
    discard();
    fields(document.getElementById("scale-fields"), kind.value === "scale_pool");
    fields(document.getElementById("drain-fields"), (kind.value === "drain_runner" || kind.value === "stop_slot"));
    fields(document.getElementById("size-fields"), kind.value === "pin_size");
  };
  form.addEventListener("input", change);
  change();
  document.getElementById("discard-preview").addEventListener("click", () => {if(!busy) {discard(); previewButton.focus()}});
  confirm.addEventListener("change", () => commit.disabled = !confirm.checked || !intent || busy);
  const post = async (route, body) => {
    const response = await fetch(route, {
      method: "POST", credentials: "same-origin", cache: "no-store",
      headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)
    });
    let value;
    try { value = await response.json(); } catch { throw Error("Operation request failed."); }
    if (!response.ok) { const error = Error(value.error || "Operation request failed."); error.status = response.status; throw error; }
    return value;
  };
  const render = (node, operation) => {
    node.replaceChildren();
    const entries = [
      ["Action", operation.kind], ["Target", operation.target], ["Status", operation.status],
      ["Impact", operation.message], ["Affected jobs", operation.affected_jobs?.join(", ") || "None observed"],
      ["Limit", operation.limit], ["Duration (seconds)", operation.duration_seconds], ["Configured size", operation.size],
      ["Next size",operation.sizing_decision?.size?.id],["Rule",operation.sizing_decision?.rule],["Reason",operation.sizing_decision?.reason],["Confidence",operation.sizing_decision?.evidence?.confidence],
      ["Generation", operation.generation], ["Intent expires", operation.expires_at], ["Scale expires", operation.scale_expires_at], ["Operation ID",operation.id]
    ];
    for (const [label, value] of entries) {
      if (value === undefined || value === null) continue;
      const dt = document.createElement("dt"), dd = document.createElement("dd");
      dt.textContent = label; dd.textContent = String(value);
      node.append(dt, dd);
    }
  };
  const setBusy = value => {
    busy = value;
    previewButton.disabled = value;
    for (const input of [kind, target, limit, duration, generation, size]) {
      if (value) input.disabled = true;
    }
    if (!value) {
      kind.disabled = false;
      target.disabled = false;
      fields(document.getElementById("scale-fields"), kind.value === "scale_pool");
      fields(document.getElementById("drain-fields"), (kind.value === "drain_runner" || kind.value === "stop_slot"));
    fields(document.getElementById("size-fields"), kind.value === "pin_size");
    }
    commit.disabled = value || !confirm.checked || !intent;
  };
  form.addEventListener("submit", async event => {
    event.preventDefault();
    if (busy) return;
    discard(); result.hidden = true;
    const body = {kind: kind.value, target: target.value.trim()};
    if (kind.value === "scale_pool") Object.assign(body, {limit: Number(limit.value), duration_seconds: Number(duration.value)});
    if ((kind.value === "drain_runner" || kind.value === "stop_slot")) body.generation = Number(generation.value);
    if (kind.value === "pin_size") body.size=size.value.trim();
    setBusy(true);
    message.textContent = "Checking impact…";
    try {
      const operation = await post("/v1/operations/preview", body);
      intent = operation.id;
      retryKey = crypto.randomUUID();
      render(document.getElementById("operation-preview"), operation);
      review.hidden = false;
      document.getElementById("review-heading").focus({preventScroll: true});
      review.scrollIntoView({block: "start"});
      message.textContent = "Preview ready to review.";
    } catch (error) { message.textContent = error.message; }
    finally { setBusy(false); }
  });
  commit.addEventListener("click", async () => {
    if (busy || !intent || !confirm.checked) return;
    setBusy(true);
    message.textContent = "Submitting confirmed operation…";
    reviewMessage.textContent = message.textContent;
    try {
      const operation = await post("/v1/operations/commit", {intent_id: intent, idempotency_key: retryKey, confirm: true});
      render(document.getElementById("operation-outcome"), operation);
      document.getElementById("operation-link").href = "/operations/" + encodeURIComponent(operation.id);
      result.hidden = false;
      discard();
      message.textContent = "Operation recorded.";
      document.getElementById("result-heading").focus({preventScroll: true});
      result.scrollIntoView({block: "start"});
    } catch (error) {
      if (error.status && error.status < 500) {
        message.textContent = error.message + " Refresh the target and create a new preview if you still intend the change.";
        discard();
      } else {
        message.textContent = error.message + " Retry the same confirmation to preserve the operation key.";
        reviewMessage.textContent = message.textContent;
      }
    } finally { setBusy(false); }
  });
}

const refreshOperation = document.getElementById("refresh-operation");
if (refreshOperation) {
  const freshness = document.getElementById("operation-freshness");
  let busy = false;
  let lastSuccess = Date.now();
  const update = async () => {
    if (busy) return;
    busy = true;
    refreshOperation.disabled = true;
    try {
      const response = await fetch(location.pathname, {cache: "no-store", credentials: "same-origin"});
      if (!response.ok) throw Error("Operation unavailable");
      const page = new DOMParser().parseFromString(await response.text(), "text/html");
      const details = page.querySelector("#operation-detail dl");
      if (!details) throw Error("Operation unavailable");
      document.querySelector("#operation-detail dl").replaceWith(details);
      freshness.textContent = "Updated just now.";
      lastSuccess = Date.now();
    } catch {
      freshness.textContent = Date.now()-lastSuccess>30000 ? "Stale operation observation." : "Refresh failed. Showing last observation.";
    } finally {
      busy = false;
      refreshOperation.disabled = false;
    }
  };
  refreshOperation.addEventListener("click", update);
  setInterval(() => {if(!document.hidden) update()},4000);
}
