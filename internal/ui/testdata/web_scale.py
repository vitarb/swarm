"""Playwright checks for large synthetic runs. Timing data is diagnostic."""
import math
import sys
from pathlib import Path

from playwright.sync_api import sync_playwright
from web_browser import assert_no_overflow, maybe_shot


def key_timings(page):
    # Measure from the actual key timestamp through a paint with a new
    # selection. Include time blocked on the browser's main thread.
    page.evaluate("""() => {
      window.keyTimes = [];
      const selected = () => document.querySelector(".live-tile.selected")?.dataset.agent;
      let before = selected();
      addEventListener("keydown", e => {
        if (!["ArrowLeft", "ArrowRight"].includes(e.key)) return;
        function measure() {
          if (!selected() || before === selected()) return requestAnimationFrame(measure);
          before = selected();
          requestAnimationFrame(() => keyTimes.push(performance.now() - e.timeStamp));
        }
        requestAnimationFrame(measure);
      }, {capture: true, signal: (window.keys = new AbortController()).signal});
    }""")
    for n in range(20):
        page.keyboard.press("ArrowLeft" if n % 2 else "ArrowRight")
        page.wait_for_function("n => keyTimes.length > n", arg=n)
    return page.evaluate("() => { keys.abort(); return keyTimes; }")


def measure_live(page, repeats=5):
    page.locator("#main").focus()
    times = [sorted(key_timings(page)) for _ in range(repeats)]
    print("Live key-to-paint p95 (ms)", [round(row[math.ceil(.95 * len(row)) - 1], 1) for row in times], flush=True)


def bounded_rows(page, container):
    # Check the scrollable viewport, not a hardcoded maximum device size.
    info = page.locator(container).evaluate("""box => {
      const rows = box.querySelectorAll(".row[data-id], tr.item[data-id], .agent-group");
      return {
        height: box.clientHeight, rows: rows.length, rowHeight: rows[0]?.offsetHeight,
        options: document.querySelectorAll("#livePane option").length,
        elements: document.querySelectorAll("*").length
      };
    }""")
    assert info["rows"] and info["rowHeight"], info
    assert info["rows"] <= math.ceil(info["height"] / info["rowHeight"]) + 16, info
    print(container, info, flush=True)


def resize(page, width, height):
    page.set_viewport_size({"width": width, "height": height})
    page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")


def exercise(page, agents, runs, shots):
    page.wait_for_selector("#runList .card.on")
    page.wait_for_selector(".live-tile.selected")
    page.wait_for_function("() => document.querySelectorAll('.live-tile .live-code').length === 6")
    snippets = page.locator(".live-tile .live-code").all_text_contents()
    assert any("a[0] < b[0]" in s for s in snippets)
    assert any("München · Zürich" in s for s in snippets)
    assert page.locator("#railCount").inner_text() == str(runs)
    assert_no_overflow(page, "Live")
    first = page.locator(".live-tile.selected .live-action").inner_text()
    page.wait_for_function("""s => {
        const action = document.querySelector('.live-tile.selected .live-action');
        return action && action.innerText !== s;
    }""", arg=first)
    if agents == 2000:
        if shots:
            page.locator("#railBtn").click()
            page.locator("#miniTimeline").evaluate("el => el.scrollTop = 0")
            page.wait_for_selector(".group-toggle[aria-expanded=true]")
            maybe_shot(page, shots, "swarm-scale.png")
            page.locator("#railBtn").click()
        # A fresh log event must arrive without losing the mounted code or
        # selection. The page watch and log reads run on independent clocks.
        snippet = page.locator(".live-tile.selected .live-code").element_handle()
        recent = page.locator(".live-tile.selected .live-recent").inner_text()
        page.wait_for_function("""s => {
            const events = document.querySelector('.live-tile.selected .live-recent');
            return events && events.innerText !== s && events.innerText.includes("Checking segment");
        }""", arg=recent)
        assert snippet.evaluate("el => el.isConnected && !!el.closest('.live-tile.selected')")
    if runs > 1:
        page.locator("#runList .card").nth(-1).click()
        page.wait_for_selector('#runList .card:last-child.on')
        page.wait_for_selector(".live-tile.selected .live-code")
        assert page.locator(".live-tile").count() == 6
        return

    bounded_rows(page, "#miniTimeline")
    assert page.locator("#groupAgents").get_attribute("aria-pressed") == "true"

    # Open and close a branch, then test the ungrouped (largest) list.
    group = page.locator(".group-toggle").first
    state = group.get_attribute("aria-expanded")
    group.click()
    assert group.get_attribute("aria-expanded") != state
    group.click()
    assert group.get_attribute("aria-expanded") == state
    page.locator("#groupAgents").click()
    bounded_rows(page, "#miniTimeline")
    page.locator("#main").focus()
    page.keyboard.press("g")
    page.wait_for_function("() => document.querySelectorAll('.live-tile').length === 1")
    assert page.locator("#livePane option").count() < 100
    page.keyboard.press("g")
    page.wait_for_selector(".live-tile.selected")

    if agents == 2000:
        measure_live(page)
    else:
        page.keyboard.press("ArrowLeft")
        page.wait_for_selector('.live-tile[data-agent="agent-5000"]')
        page.keyboard.press("ArrowRight")
        page.wait_for_selector('.live-tile.selected[data-agent="agent-0001"]')
    for view, row in [("list", "tr.item"), ("timeline", ".row")]:
        page.locator(f'#viewSeg [data-view="{view}"]').click()
        page.wait_for_selector("#body " + row)
        bounded_rows(page, "#body")
        first_id = page.locator(f"#body {row}[data-id]").first.get_attribute("data-id")
        page.locator("#body").evaluate("el => el.scrollTop = el.scrollHeight")
        page.wait_for_selector(f'#body {row}[data-id="{first_id}"]', state="detached")
        bounded_rows(page, "#body")
        assert_no_overflow(page, view)
        resize(page, 390, 844)
        bounded_rows(page, "#body")
        assert_no_overflow(page, view + " mobile")
        maybe_shot(page, shots, f"scale-{agents}-{view}-mobile.png")
        resize(page, 1920, 1080)

    page.keyboard.press("Control+k")
    page.wait_for_selector("#agentSearch:focus")
    target = f"agent-{agents:04d}"
    search = page.locator("#agentSearch")
    search.fill(target)
    page.wait_for_selector(f'#body .row[data-id="{target}"]')
    assert page.locator("#body .row[data-id]").count() == 1
    search.press("Enter")
    assert page.locator("#drawer .d-title-line .aid").inner_text() == target
    page.keyboard.press("Escape")
    if agents == 2000:
        page.locator("#main").focus()
        page.keyboard.press("a")
        page.wait_for_selector("#filterBypass")
        page.wait_for_selector("#drawer:not([hidden])")
        assert page.locator("#drawer .d-title-line .aid").inner_text() != target
        page.keyboard.press("Escape")
    search.fill("")
    page.locator("#agentState").select_option("running")
    page.wait_for_selector("#body .row[data-id]")
    matched, total = map(int, page.locator("#agentCount").inner_text().split("/"))
    assert total == agents and 0 < matched <= total
    assert (matched == total) == (agents == 5000)
    page.locator("#viewSeg [data-view=live]").click()
    for width, height in [(1280, 800), (2560, 1440), (390, 844)]:
        resize(page, width, height)
        assert_no_overflow(page, f"Live at {width}")
        assert 1 <= page.locator(".live-tile").count() <= 6
        maybe_shot(page, shots, f"scale-{agents}-{width}.png")


def run(url, chromium, agents, runs, shots=""):
    if shots:
        Path(shots).mkdir(parents=True, exist_ok=True)
    with sync_playwright() as pw:
        browser = pw.chromium.launch(executable_path=chromium, headless=True)
        page = browser.new_page(viewport={"width": 1920, "height": 1080}, timezone_id="UTC")
        page.set_default_timeout(10000)
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.goto(url, wait_until="domcontentloaded")
        try:
            exercise(page, agents, runs, shots)
            assert not errors, errors
        finally:
            if errors:
                print(errors)
            maybe_shot(page, shots, f"scale-{agents}-end.png")
            browser.close()


if __name__ == "__main__":
    run(sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), *sys.argv[5:])
