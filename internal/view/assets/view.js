const refresh = document.getElementById("refresh");
if (refresh) {
  const freshness = document.getElementById("freshness");
  let lastSuccess = Date.now();
  let busy = false;

  async function update() {
    if (busy) return;
    busy = true;
    refresh.disabled = true;
    try {
      const response = await fetch(location.pathname, {cache: "no-store", credentials: "same-origin"});
      if (!response.ok) throw Error("Job lookup failed");
      const page = new DOMParser().parseFromString(await response.text(), "text/html");
      const observations = page.querySelector("#observations");
      if (!observations) throw Error("Job evidence unavailable");
      for (const selector of ["#observations", ".status"]) {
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
      freshness.textContent = "Updated just now.";
    } catch {
      const stale = Date.now() - lastSuccess > 30000;
      freshness.textContent = stale ? "Stale observations · refresh failed." : "Refresh failed · showing last observation.";
    } finally {
      busy = false;
      refresh.disabled = false;
    }
  }

  refresh.addEventListener("click", update);
  setInterval(() => {
    if (!document.hidden) update();
  }, 5000);
}
