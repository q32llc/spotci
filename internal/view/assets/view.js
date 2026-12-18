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
      for (const selector of ["#observations", ".status", "#overview", "#explanation"]) {
        const current = document.querySelector(selector);
        const next = page.querySelector(selector);
        if (current && next) current.replaceWith(next);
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
