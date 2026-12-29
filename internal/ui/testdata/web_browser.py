#!/usr/bin/env python3
"""Headless Chromium regression suite for the Swarm Web UI."""
import os
import sys
from pathlib import Path
from playwright.sync_api import sync_playwright


def assert_no_overflow(page, label, tolerance=2):
    dims = page.evaluate("""() => ({
        docScroll: document.documentElement.scrollWidth,
        docClient: document.documentElement.clientWidth,
        bodyScroll: document.body.scrollWidth,
        bodyClient: document.body.clientWidth,
    })""")
    assert dims["docScroll"] <= dims["docClient"] + tolerance, f"{label}: horizontal overflow {dims}"


def maybe_shot(page, shots_dir, name):
    if shots_dir:
        page.screenshot(path=str(Path(shots_dir) / name), full_page=False)


def wait_for_dashboard(page):
    page.wait_for_selector("#runList .card", state="attached", timeout=10000)
    page.wait_for_selector("#body .row, #body table", timeout=10000)


def check_list_columns(page, label, expected_mins):
    cols = page.evaluate("""() => {
        const ths = [...document.querySelectorAll("table.grid thead th")];
        const firstRow = document.querySelector("table.grid tbody tr.item");
        const tds = firstRow ? [...firstRow.querySelectorAll("td")] : [];
        return ths.map((th, i) => {
            const tr = th.getBoundingClientRect();
            const td = tds[i] ? tds[i].getBoundingClientRect() : { width: 0 };
            return {
                name: th.textContent.trim(),
                visible: getComputedStyle(th).display !== "none" && tr.width > 0,
                thWidth: Math.round(tr.width),
                tdWidth: Math.round(td.width),
            };
        });
    }""")
    assert len(cols) == 8, f"{label}: expected 8 table columns, got {cols}"
    for col, (want_name, min_w, max_w) in zip(cols, expected_mins):
        assert col["name"].lower() == want_name.lower(), f"{label}: header mismatch {col} vs {want_name}"
        assert col["visible"], f"{label}: column {want_name} hidden: {col}"
        assert col["thWidth"] >= min_w, f"{label}: column {want_name} too narrow ({col['thWidth']}px < {min_w}px): {cols}"
        if max_w is not None:
            assert col["thWidth"] <= max_w, f"{label}: column {want_name} hogging width ({col['thWidth']}px > {max_w}px): {cols}"
    return cols


def run_suite(url, chromium_path, shots_dir):
    errors = []
    with sync_playwright() as pw:
        browser = pw.chromium.launch(executable_path=chromium_path, headless=True)

        # ---- 1680x960 (wide desktop: Runs + Live/Timeline + docked Telemetry Rail) ----
        ctx = browser.new_context(viewport={"width": 1680, "height": 960})
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(f"1680 pageerror: {e}"))
        page.on("console", lambda m: errors.append(f"1680 console.{m.type}: {m.text}") if m.type == "error" else None)
        page.goto(url, wait_until="domcontentloaded")
        wait_for_dashboard(page)
        # The first render precedes the run list. Keep the saved filter until
        # the server has actually reported which repositories are available.
        repo = page.locator("#repoFilter")
        selected = repo.select_option(label="swarm")[0]
        page.reload(wait_until="domcontentloaded")
        wait_for_dashboard(page)
        assert repo.input_value() == selected, "reload lost the selected repository"
        assert page.locator("#runList .card").count() == 1
        repo.select_option(value="")
        page.wait_for_selector("#livePane .live-tile .live-code", timeout=10000)
        page.wait_for_selector("#telemetryRail:not([hidden]) .slot-grid .slot-sq", timeout=10000)
        assert_no_overflow(page, "1680 Live")

        # Telemetry rail auto-docks at 1680px, hides duplicate #runHosts, and renders hero KPIs + slot squares.
        trail_state = page.evaluate("""() => {
            const nodeA = document.querySelector('#telemetryRail .tr-node[data-node="node-a"]');
            return {
                docked: document.getElementById("app").classList.contains("telemetry-docked"),
                railW: Math.round(document.getElementById("telemetryRail").getBoundingClientRect().width),
                runHostsDisplay: getComputedStyle(document.getElementById("runHosts")).display,
                slotBtns: document.querySelectorAll("#telemetryRail button.slot-sq").length,
                nodeASlotsTotal: nodeA ? nodeA.querySelectorAll(".slot-sq").length : 0,
                nodeASlotsFilled: nodeA ? nodeA.querySelectorAll(".slot-sq.slot-live, .slot-sq.slot-check, .slot-sq.slot-wait, .slot-sq.slot-other").length : 0,
                text: document.getElementById("telemetryRail").innerText,
            };
        }""")
        assert trail_state["docked"] and trail_state["railW"] >= 220, f"1680: expected docked telemetry rail: {trail_state}"
        assert trail_state["runHostsDisplay"] == "none", f"1680: #runHosts should hide when telemetry rail is docked: {trail_state}"
        assert trail_state["slotBtns"] >= 2, f"1680: expected clickable slot squares in telemetry rail: {trail_state}"
        assert trail_state["nodeASlotsTotal"] == 4 and trail_state["nodeASlotsFilled"] == 2, f"1680: node-a slot squares must match 2/4: {trail_state}"
        assert "TOKENS" in trail_state["text"].upper() and "WORKERS" in trail_state["text"].upper() and "node-a" in trail_state["text"], f"1680: telemetry rail content incomplete: {trail_state}"
        assert "94/256G" in trail_state["text"], f"1680: expected RAM denominator 94/256G in telemetry rail: {trail_state}"
        maybe_shot(page, shots_dir, "1680-live.png")

        # Switch to full Timeline view at 1680px: verify controls, phase segments, anomaly badge, and Nodes & GPUs track.
        page.locator('#viewSeg button[data-view="timeline"]').click()
        page.wait_for_selector("#tlBar .tl-legend", timeout=5000)
        page.wait_for_selector("#stage .span.has-phases .pseg", timeout=5000)
        page.wait_for_selector("#stage .tmark.err", timeout=5000)
        page.wait_for_selector("#tlHw:not([hidden]) .hw-row svg rect", timeout=5000)
        assert_no_overflow(page, "1680 Timeline")
        hw_text = page.locator("#tlHw").inner_text()
        assert "GPU 72%" in hw_text and "CPU 19%" in hw_text, f"1680 Timeline: #tlHw live readout must match telemetry rail: {hw_text!r}"
        maybe_shot(page, shots_dir, "1680-timeline.png")

        # Test window zoom (1m) and Pause button, then restore Full.
        page.locator('#tlBar button[data-win="60"]').click()
        assert page.locator('#tlBar button[data-win="60"]').get_attribute("aria-pressed") == "true"
        page.locator("#tlPause").click()
        assert page.locator("#tlPause").get_attribute("aria-pressed") == "true"
        page.locator("#tlPause").click()
        assert page.locator("#tlPause").get_attribute("aria-pressed") == "false"
        page.locator('#tlBar button[data-win="full"]').click()

        # Collapse and expand the Nodes & GPUs correlation track.
        page.locator("#tlHw .hw-head").click()
        assert page.locator("#tlHw .hw-rows").count() == 0, "1680 Timeline: expected #tlHw rows collapsed"
        page.locator("#tlHw .hw-head").click()
        assert page.locator("#tlHw .hw-rows .hw-row").count() == 2, "1680 Timeline: expected 2 #tlHw rows expanded"

        # Clicking the [3] tool-error badge on root-fail opens root-fail's Log tab in Drawer.
        page.locator('#stage .row[data-id="root-fail"] .tmark.err').click()
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        assert page.locator("#drawer .d-title-line .aid").inner_text().strip() == "root-fail"
        assert page.locator("#drawer .tabs button.on").inner_text().strip().lower().startswith("log")
        maybe_shot(page, shots_dir, "1680-timeline-drawer.png")
        # Clicking the Telemetry button while Drawer is open in Timeline closes Drawer and restores Telemetry rail.
        page.locator("#telemetryBtn").click()
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)
        page.wait_for_selector("#telemetryRail:not([hidden])", timeout=5000)

        # Verify List view at 1680px keeps all 8 columns clean alongside both rails.
        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector("table.grid tbody tr.item", timeout=5000)
        assert_no_overflow(page, "1680 List")
        # Single-lead run must show zero multi-lead owner bars/tags.
        assert page.locator(".owner-bar:not([hidden]), .owner-tag:not([hidden])").count() == 0, "1680: single-lead run must not render multi-lead owner chrome"
        maybe_shot(page, shots_dir, "1680-list.png")

        # ---- Multi-lead run (r-browser-multi) at 1680x960 ------------------
        page.locator('#runList .card[data-key="r-browser-multi"]').click()
        page.wait_for_selector('#membersStrip button.member-chip[data-member="peer-alerts"]', timeout=5000)
        page.locator('#viewSeg button[data-view="live"]').click()
        page.wait_for_selector('#miniTimeline .row[data-id="sim-wire"]', timeout=5000)
        page.wait_for_selector('#livePane .live-tile[data-agent="alerts-engine"]', timeout=5000)
        assert_no_overflow(page, "1680 Multi-lead Live")

        # 1. Participant chip IDs must never wrap across two lines, and no stray 'null' text node.
        members_text = page.locator("#membersStrip").inner_text()
        assert "null" not in members_text.lower(), f"1680 Multi: stray null in #membersStrip: {members_text!r}"
        chip_heights = page.evaluate("""() => [...document.querySelectorAll('#membersStrip .member-chip .mono')].map(el => ({
            text: el.textContent,
            h: Math.round(el.getBoundingClientRect().height),
        }))""")
        assert len(chip_heights) == 2 and all(c["h"] <= 24 for c in chip_heights), f"1680 Multi: participant ID wrapped: {chip_heights}"

        # 2. Active sidebar card token total must sync live with header & telemetry rail (96.8k, not stale 50.0k).
        tok_sync = page.evaluate("""() => ({
            rail: document.querySelector('#runList .card[data-key="r-browser-multi"]')?.innerText || "",
            head: document.getElementById("head")?.innerText || "",
            trail: document.getElementById("telemetryRail")?.innerText || "",
        })""")
        assert "96.8k" in tok_sync["rail"] and "96.8k" in tok_sync["head"] and "96.8k" in tok_sync["trail"], f"1680 Multi: token mismatch across rail/head/telemetry: {tok_sync}"
        assert "cancelled" in tok_sync["trail"].lower(), f"1680 Multi: telemetry rail WORKERS missing cancelled count: {tok_sync['trail']!r}"

        # 3. No duplicated held/cancelled status labels.
        mini_text = page.locator("#miniTimeline").inner_text().lower()
        assert "held · held" not in mini_text, f"1680 Multi: duplicated held wording: {mini_text!r}"
        assert "cancelled · cancelled" not in mini_text, f"1680 Multi: duplicated cancelled wording: {mini_text!r}"

        # 4. Multi-lead owner attribution renders cleanly without crushing Live tile titles.
        assert page.locator('#miniTimeline .row[data-id="alerts-engine"] .owner-bar:not([hidden])').count() == 1
        assert page.locator('#livePane .live-tile[data-agent="alerts-engine"] .owner-bar:not([hidden])').count() == 1
        assert "@peer-alerts" in page.locator('#livePane .live-tile[data-agent="alerts-engine"] .live-meta').inner_text()
        maybe_shot(page, shots_dir, "1680-multilead-live.png")

        # 5. Full Timeline: live upstream (alerts-engine) -> waiting downstream (sim-wire) edge MUST be drawn,
        # and @peer-alerts lives in .label-sub so .label-top keeps the title readable!
        page.locator('#viewSeg button[data-view="timeline"]').click()
        page.wait_for_selector('#stage .row[data-id="sim-wire"]', timeout=5000)
        assert_no_overflow(page, "1680 Multi-lead Timeline")
        edges = page.evaluate("""() => [...document.querySelectorAll('#edges g')].map(g => g.dataset.key)""")
        assert "from:ledger-summary:sim-wire" in edges, f"1680 Multi Timeline: missing completed edge: {edges}"
        assert "from:alerts-engine:sim-wire" in edges, f"1680 Multi Timeline: missing LIVE upstream -> waiting edge: {edges}"
        assert page.locator('#stage .row[data-id="alerts-engine"] .label-sub .owner-tag:not([hidden])').inner_text().strip() == "@peer-alerts"
        atitle_w = page.evaluate("""() => Math.round(document.querySelector('#stage .row[data-id="alerts-engine"] .atitle').getBoundingClientRect().width)""")
        assert atitle_w >= 40, f"1680 Multi Timeline: alerts-engine title crushed ({atitle_w}px)"
        maybe_shot(page, shots_dir, "1680-multilead-timeline.png")

        # 6. Clicking peer-alerts chip spotlights peer-alerts agents and dims sim-lead-a agents; Esc clears.
        peer = page.locator('#membersStrip button.member-chip[data-member="peer-alerts"]')
        chip = peer.element_handle()
        peer.click()
        assert chip.evaluate("el => el.isConnected && document.activeElement === el"), "filter click lost participant focus"
        filter_state = page.evaluate("""() => ({
            peerDim: document.querySelector('#stage .row[data-id="alerts-engine"]').classList.contains("owner-dim"),
            peerHi: document.querySelector('#stage .row[data-id="alerts-engine"]').classList.contains("owner-hi"),
            leadDim: document.querySelector('#stage .row[data-id="ledger-summary"]').classList.contains("owner-dim"),
            showAllVisible: !!document.querySelector('#membersStrip .member-clear:not([hidden])'),
        })""")
        assert not filter_state["peerDim"] and filter_state["peerHi"] and filter_state["leadDim"] and filter_state["showAllVisible"], f"1680 Multi filter broken: {filter_state}"
        maybe_shot(page, shots_dir, "1680-multilead-filter.png")
        page.keyboard.press("Escape")
        # Keep the pointer over the chip across paint. Replacing it can fire
        # another mouseenter and immediately dim the cleared rows again.
        page.evaluate("() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))")
        assert chip.evaluate("el => el.isConnected && document.activeElement === el")
        assert peer.get_attribute("aria-pressed") == "false"
        assert page.locator("#membersStrip .member-clear").is_hidden()
        assert not page.evaluate('() => document.querySelector(\'#stage .row[data-id="ledger-summary"]\').classList.contains("owner-dim")'), "1680 Multi: Esc did not clear member filter"

        peer.click()
        assert peer.get_attribute("aria-pressed") == "true"
        page.locator("#membersStrip .member-clear").click()
        assert peer.get_attribute("aria-pressed") == "false"
        assert page.locator("#stage .row.owner-dim, #stage .row.owner-hi").count() == 0

        # 7. Multi-lead List view shows owner bars and @peer-alerts cleanly with zero overflow.
        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector('table.grid tbody tr.item[data-id="alerts-engine"]', timeout=5000)
        assert_no_overflow(page, "1680 Multi-lead List")
        assert page.locator('table.grid tbody tr.item[data-id="alerts-engine"] .owner-tag').inner_text().strip() == "@peer-alerts"
        maybe_shot(page, shots_dir, "1680-multilead-list.png")
        ctx.close()

        # ---- 1440x900 (desktop, rail open) ---------------------------------
        ctx = browser.new_context(viewport={"width": 1440, "height": 900})
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(f"1440 pageerror: {e}"))
        page.on("console", lambda m: errors.append(f"1440 console.{m.type}: {m.text}") if m.type == "error" else None)
        page.goto(url, wait_until="domcontentloaded")
        wait_for_dashboard(page)
        page.wait_for_selector("#livePane .live-tile .live-code", timeout=10000)

        # Verify rail is open at 1440px.
        rail_w = page.evaluate("() => document.getElementById('rail').getBoundingClientRect().width")
        assert rail_w >= 280, f"1440: expected rail open, got {rail_w}"

        # Verify #runBrief shows both open waits and wrapped insight.
        brief_text = page.locator("#runBrief").inner_text()
        assert "✦" in brief_text, f"1440: missing insight in #runBrief: {brief_text!r}"
        assert "wait" in brief_text.lower(), f"1440: missing wait in #runBrief: {brief_text!r}"

        # Scroll inside worker-1's .live-code and stash a DOM handle on window.
        scroll_before = page.evaluate("""() => {
            const tile = document.querySelector("#livePane .live-tile");
            const code = tile.querySelector(".live-code");
            code.scrollTop = 120;
            window.__savedTile = tile;
            window.__savedCode = code;
            return code.scrollTop;
        }""")
        assert scroll_before >= 80, f"1440: expected scrollable .live-code, got scrollTop={scroll_before}"
        maybe_shot(page, shots_dir, "1440-live.png")

        # At 1440px (rail open), telemetry rail starts hidden; pressing 't' opens it as overlay without unmounting tiles, Esc closes it.
        assert page.locator("#telemetryRail").is_hidden(), "1440: telemetry rail should start hidden when left rail is open"
        page.keyboard.press("t")
        page.wait_for_selector("#telemetryRail:not([hidden])", timeout=5000)
        overlay_geo = page.evaluate("""() => ({
            overlay: document.getElementById("app").classList.contains("telemetry-overlay"),
            scrimVisible: !document.getElementById("telemetryScrim").hidden,
            topBottom: Math.round(document.querySelector(".top").getBoundingClientRect().bottom),
            railTop: Math.round(document.getElementById("telemetryRail").getBoundingClientRect().top),
            tileOK: window.__savedTile.isConnected && window.__savedCode.scrollTop >= 80,
        })""")
        assert overlay_geo["overlay"] and overlay_geo["scrimVisible"], f"1440: expected telemetry overlay + scrim: {overlay_geo}"
        assert overlay_geo["railTop"] >= overlay_geo["topBottom"] - 1, f"1440: telemetry overlay covered top bar: {overlay_geo}"
        assert overlay_geo["tileOK"], f"1440: telemetry overlay unmounted Live tile: {overlay_geo}"
        maybe_shot(page, shots_dir, "1440-telemetry-overlay.png")
        page.keyboard.press("Escape")
        page.wait_for_selector("#telemetryRail[hidden]", state="attached", timeout=5000)

        # Single-click a non-executing row in #miniTimeline: must select without opening Drawer or unmounting tiles.
        page.locator('#miniTimeline .row[data-id="blocked-b"]').click()
        assert page.locator("#drawer").is_hidden(), "1440: single-click in Live should not open Drawer"
        state_after_select = page.evaluate("""() => ({
            tileConnected: window.__savedTile.isConnected,
            codeConnected: window.__savedCode.isConnected,
            scrollTop: window.__savedCode.scrollTop,
            briefSel: document.querySelector("#runBrief .brief-sel")?.textContent || "",
        })""")
        assert state_after_select["tileConnected"] and state_after_select["codeConnected"], f"1440: tiles unmounted on single-click: {state_after_select}"
        assert state_after_select["scrollTop"] >= 80, f"1440: .live-code scroll reset on single-click: {state_after_select}"
        assert "blocked-b" in state_after_select["briefSel"] and "Open →" in state_after_select["briefSel"], f"1440: missing .brief-sel: {state_after_select}"

        # Double-click root-fail in #miniTimeline: opens Drawer while keeping Live workspace mounted.
        page.locator('#miniTimeline .row[data-id="root-fail"]').dblclick()
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        page.wait_for_selector("#drawer .d-body .log", timeout=5000)
        page.wait_for_selector("#drawer .d-body details summary", timeout=5000)
        drawer_text = page.locator("#drawer").inner_text()
        assert "67.7k (85% cached)" in drawer_text, f"1440: missing normalized token breakdown in Drawer: {drawer_text!r}"
        assert "stderr" in drawer_text.lower(), f"1440: missing stderr on failed agent Drawer: {drawer_text!r}"
        tok_title = page.evaluate("""() => {
            const facts = [...document.querySelectorAll("#drawer .facts > div")];
            const tok = facts.find(d => d.querySelector(".fact-k")?.textContent.toLowerCase() === "tokens");
            return tok?.querySelector(".fact-v")?.title || "";
        }""")
        assert "total processed tokens" in tok_title and "85% cached input" in tok_title, f"1440: bad token title {tok_title!r}"
        maybe_shot(page, shots_dir, "1440-live-drawer.png")

        # Verify Tab cycles Drawer tabs when focus is on timeline/body and [ toggles rail on 1-attempt Log.
        page.evaluate("() => document.getElementById('main').focus()")
        # First check [ toggles rail off on 1-attempt Log tab.
        assert not page.evaluate("() => document.getElementById('app').classList.contains('rail-off')")
        page.keyboard.press("[")
        assert page.evaluate("() => document.getElementById('app').classList.contains('rail-off')"), "1440: [ did not toggle rail on 1-attempt Log tab"
        page.keyboard.press("[")
        assert not page.evaluate("() => document.getElementById('app').classList.contains('rail-off')"), "1440: second [ did not restore rail"

        # Close Drawer with Esc: verify exact same Live tile & scrollTop remained mounted!
        page.keyboard.press("Escape")
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)
        state_after_close = page.evaluate("""() => ({
            tileConnected: window.__savedTile.isConnected,
            codeConnected: window.__savedCode.isConnected,
            scrollTop: window.__savedCode.scrollTop,
        })""")
        assert state_after_close["tileConnected"] and state_after_close["codeConnected"], f"1440: tiles unmounted across Drawer open/close: {state_after_close}"
        assert state_after_close["scrollTop"] >= 80, f"1440: scroll lost across Drawer open/close: {state_after_close}"

        # Open check-runner via dblclick and switch to Checks tab (c) to verify live streaming check output.
        page.locator('#miniTimeline .row[data-id="check-runner"]').dblclick()
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        page.keyboard.press("c")
        page.wait_for_function("""() => (document.querySelector("#drawer .d-body")?.textContent || "").includes("TestLiveCheck")""", timeout=5000)
        # Verify WAI-ARIA tablist navigation: ArrowRight switches tabs + moves focus, while Tab advances focus cleanly (no keyboard trap!).
        first_tab = page.locator("#drawer .tabs [role=tab]").first
        first_tab.focus()
        tab_before = page.locator("#drawer .tabs button.on").inner_text()
        page.keyboard.press("ArrowRight")
        tab_after = page.locator("#drawer .tabs button.on").inner_text()
        assert tab_before != tab_after, f"1440: ArrowRight in tablist did not switch tab ({tab_before!r} -> {tab_after!r})"
        focused_before_tab = page.evaluate("() => document.activeElement?.textContent?.trim() || ''")
        page.keyboard.press("Tab")
        focused_after_tab = page.evaluate("() => document.activeElement?.textContent?.trim() || ''")
        assert focused_after_tab != focused_before_tab, f"1440: Tab trapped on Drawer tab ({focused_before_tab!r})"
        page.keyboard.press("Escape")
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)

        # Switch to List view at 1440px (rail open) and verify all 8 columns + widths + focus + key '1'.
        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector("table.grid tbody tr.item", timeout=5000)
        assert_no_overflow(page, "1440 List")
        check_list_columns(page, "1440 List", [
            ("State", 90, None),
            ("Agent", 140, None),
            ("Title", 160, 420),
            ("Doing or why", 160, None),
            ("Time", 52, None),
            ("Tokens", 62, None),
            ("Output", 90, None),
            ("Checks", 100, None),
        ])
        maybe_shot(page, shots_dir, "1440-list.png")

        # Verify clicking List button moved focus to #main so Enter opens Drawer (doesn't re-click List button).
        active_id = page.evaluate("() => document.activeElement?.id || ''")
        assert active_id == "main", f"1440: expected focus on #main after setView, got {active_id!r}"
        page.keyboard.press("Enter")
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        page.keyboard.press("Escape")
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)

        # Verify pressing '1' in List view opens the FIRST VISIBLE row (root-fail), not tree row 0 (worker-1).
        first_row_id = page.locator("table.grid tbody tr.item").first.get_attribute("data-id")
        assert first_row_id == "root-fail", f"1440 List: expected first sorted row root-fail, got {first_row_id!r}"
        page.keyboard.press("1")
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        opened_id = page.locator("#drawer .d-title-line .aid").inner_text().strip()
        assert opened_id == first_row_id, f"1440 List: key '1' opened {opened_id!r}, expected first visible row {first_row_id!r}"
        page.keyboard.press("Escape")
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)

        # Fleet / Hosts navigation parity: open Hosts (This run), then click #clusterBox -> must switch to Fleet.
        page.locator('#viewSeg button[data-view="nodes"]').click()
        page.wait_for_selector(".nodes-pane", timeout=5000)
        assert page.locator(".host-nav .seg button").first.get_attribute("aria-pressed") == "true"
        page.locator("#clusterBox").click()
        assert page.locator(".host-nav .seg button").nth(1).get_attribute("aria-pressed") == "true", "1440: #clusterBox should switch from This run to Fleet"
        assert page.locator("#telemetryBtn").is_hidden(), "1440 Fleet: #telemetryBtn should hide in Fleet view"
        assert_no_overflow(page, "1440 Fleet")
        maybe_shot(page, shots_dir, "1440-fleet.png")

        # Click a "This run" agent button in host-detail -> opens its Drawer.
        host_agent_btn = page.locator(".host-detail button.link.mono").first
        assert host_agent_btn.count() == 1, "1440 Fleet: expected clickable agent button in host-detail"
        host_agent_btn.click()
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        page.keyboard.press("Escape")
        ctx.close()

        # ---- 1280x800 (rail OPEN — user amendment) -------------------------
        ctx = browser.new_context(viewport={"width": 1280, "height": 800})
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(f"1280 pageerror: {e}"))
        page.on("console", lambda m: errors.append(f"1280 console.{m.type}: {m.text}") if m.type == "error" else None)
        page.goto(url, wait_until="domcontentloaded")
        wait_for_dashboard(page)

        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector("table.grid tbody tr.item", timeout=5000)
        rail_w = page.evaluate("() => document.getElementById('rail').getBoundingClientRect().width")
        assert rail_w >= 280, f"1280 List: expected rail open, got {rail_w}"
        assert_no_overflow(page, "1280 List")
        check_list_columns(page, "1280 List", [
            ("State", 88, None),
            ("Agent", 138, None),
            ("Title", 120, 320),
            ("Doing or why", 140, None),
            ("Time", 52, None),
            ("Tokens", 62, None),
            ("Output", 88, None),
            ("Checks", 96, None),
        ])
        maybe_shot(page, shots_dir, "1280-list.png")

        # Also check Live at 1280px: telemetry stays overlay-on-demand so 2-column code tiles stay unclipped.
        page.locator('#viewSeg button[data-view="live"]').click()
        page.wait_for_selector("#livePane .live-tile", timeout=5000)
        assert page.locator("#telemetryRail").is_hidden(), "1280 Live: telemetry rail should stay collapsed by default to preserve live code width"
        assert_no_overflow(page, "1280 Live")
        maybe_shot(page, shots_dir, "1280-live.png")
        ctx.close()

        # ---- 900x800 (tablet / split window) -------------------------------
        ctx = browser.new_context(viewport={"width": 900, "height": 800})
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(f"900 pageerror: {e}"))
        page.on("console", lambda m: errors.append(f"900 console.{m.type}: {m.text}") if m.type == "error" else None)
        page.goto(url, wait_until="domcontentloaded")
        wait_for_dashboard(page)
        page.wait_for_selector("#livePane .live-tile", timeout=10000)
        assert_no_overflow(page, "900 Live")
        maybe_shot(page, shots_dir, "900-live.png")

        # Single-click selects without unmounting tiles at 900px, and Drawer open/close preserves tile.
        page.evaluate("() => { window.__t900 = document.querySelector('#livePane .live-tile'); }")
        page.locator('#miniTimeline .row[data-id="blocked-c"]').click()
        assert page.locator("#drawer").is_hidden(), "900: single-click should not open Drawer"
        assert page.evaluate("() => window.__t900.isConnected"), "900: tile unmounted on single-click"
        page.locator('#miniTimeline .row[data-id="review-done"]').dblclick()
        page.wait_for_selector("#drawer:not([hidden])", timeout=5000)
        page.keyboard.press("Escape")
        page.wait_for_selector("#drawer[hidden]", state="attached", timeout=5000)
        assert page.evaluate("() => window.__t900.isConnected"), "900: tile unmounted across Drawer open/close"

        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector("table.grid tbody tr.item", timeout=5000)
        assert_no_overflow(page, "900 List")
        ctx.close()

        # ---- 520x900 (narrow mobile) ---------------------------------------
        ctx = browser.new_context(viewport={"width": 520, "height": 900})
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(f"520 pageerror: {e}"))
        page.on("console", lambda m: errors.append(f"520 console.{m.type}: {m.text}") if m.type == "error" else None)
        page.goto(url, wait_until="domcontentloaded")
        wait_for_dashboard(page)

        page.locator('#viewSeg button[data-view="list"]').click()
        page.wait_for_selector("table.grid tbody tr.item", timeout=5000)
        assert_no_overflow(page, "520 List")
        # Unreported token cell must NOT have data-reported="1" (avoids "— tokens").
        unreported_flag = page.evaluate("""() => {
            const row = document.querySelector('table.grid tbody tr.item[data-id="blocked-b"]');
            return row?.cells[5]?.dataset.reported || "";
        }""")
        assert unreported_flag == "", f"520 List: unreported row should not set data-reported: {unreported_flag!r}"
        maybe_shot(page, shots_dir, "520-list.png")

        page.locator('#viewSeg button[data-view="nodes"]').click()
        page.wait_for_selector(".nodes-pane", timeout=5000)
        assert_no_overflow(page, "520 Fleet")
        maybe_shot(page, shots_dir, "520-fleet.png")
        ctx.close()

        browser.close()

    assert not errors, f"Browser errors:\n" + "\n".join(errors)


if __name__ == "__main__":
    if len(sys.argv) < 3:
        sys.exit("usage: web_browser.py <url> <chromium_path> [shots_dir]")
    shots = sys.argv[3] if len(sys.argv) > 3 else ""
    if shots:
        os.makedirs(shots, exist_ok=True)
    run_suite(sys.argv[1], sys.argv[2], shots)
