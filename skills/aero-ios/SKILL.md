---
name: aero-ios
description: Control physical iOS 15–27+ devices and Xcode Simulators via aero-ios MCP & CLI using #E1 UI refs, snapshotId anti-popup guards, zero-WDA CoreMediaIO screenshots, crash log triage, and WebKit H5 inspection.
---

# aero-ios — AI Coding Agent Real-iPhone Testing Skill

Use this workflow whenever verifying iOS code changes on physical iPhones or booted Xcode Simulators via `aero-ios` MCP tools or CLI.

## Golden Rules

1. **UI tree first — never burn vision tokens blindly**:
   - Call `dump_ui_hierarchy` first to obtain compact `#E1..#En` interactive element handles and `snapshotId`.
   - Only call `capture_screenshot` when verifying visual layout, colors, icons, or custom Canvas/game views.
2. **Always pass `expectedSnapshotId` on `tap` and `input_text`**:
   - Pass the latest `snapshotId` returned by `dump_ui_hierarchy` into `tap(ref="#E1", expectedSnapshotId="snap_...")`.
   - If an unexpected iOS permission alert ("Allow While Using App", notifications, Face ID, update prompt) pops up, `aero-ios` aborts with `STALE_SNAPSHOT`. Re-call `dump_ui_hierarchy`, handle the alert first, then resume the flow.
3. **Share live 60fps stream pool when `aero-ios up` is running**:
   - If the developer has `aero-ios up` open in their browser, `aero-ios mcp` automatically proxies through it so the developer watches your actions live at 60fps without USB contention.
4. **Close the bug-triage loop**:
   - After reproducing a bug or crash, call `read_device_logs` and `list_crashes` / `read_crash` (`.ips` reports), fix the Swift/Objective-C/RN/Flutter code, re-install via `install_app`, and re-verify immediately.

## Standard 4-Step Verification Loop

1. `list_devices` → verify the target iPhone or Simulator UDID is online.
2. `install_app(filePath=...)` + `launch_app(bundleId=...)` → push and launch the fresh `.ipa` or `.app`.
3. `dump_ui_hierarchy` → `tap(ref="#E...", expectedSnapshotId=...)` / `input_text` / `swipe` (or `list_webviews` + `eval_webview_js` for WKWebView H5 screens).
4. `read_device_logs` + `list_crashes` → confirm zero crashes/errors, or pull `.ips` report and patch code.
