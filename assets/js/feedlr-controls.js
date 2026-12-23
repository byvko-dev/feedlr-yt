/* The media element owns the clock. Changing tracks must not replace it. */
(function (global) {
  "use strict";

  const icons = {
    play: "M6 4v16l13-8z",
    pause: "M6 4h4v16H6zM14 4h4v16h-4z",
    rewind: "M3 8V3m0 5h5M3 8a10 10 0 1 1 0 9M7 11l2-1v6m4-4a2 2 0 0 1 4 0v2a2 2 0 0 1-4 0z",
    forward: "M21 8V3m0 5h-5m5 0a10 10 0 1 0 0 9M7 11l2-1v6m4-4a2 2 0 0 1 4 0v2a2 2 0 0 1-4 0z",
    close: "M6 6l12 12M6 18L18 6",
    settings: "M3 7h4m6 0h8M3 17h8m6 0h4M7 7a3 3 0 1 0 6 0 3 3 0 1 0-6 0M11 17a3 3 0 1 0 6 0 3 3 0 1 0-6 0",
    expand: "M4 10V5h5m6 0h5v5M4 14v5h5m6 0h5v-5",
    shrink: "M9 5v5H4m16 0h-5V5M9 19v-5H4m16 0h-5v5",
    chapters: "M4 6h1m4 0h11M4 12h1m4 0h11M4 18h1m4 0h11",
    back: "M15 5l-7 7 7 7",
    pip: "M3 5h18v14H3zM11 11h7v5h-7z",
  };

  function element(parent, tag, className, text) {
    const node = document.createElement(tag);
    node.className = className;
    if (text) node.textContent = text;
    parent.append(node);
    return node;
  }
  function icon(button, name, label) {
    if (button.title === label) return;
    button.title = label;
    button.setAttribute("aria-label", label);
    button.innerHTML = `<svg aria-hidden="true" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" stroke-linecap="round" fill="${name === "play" || name === "pause" ? "currentColor" : "none"}"><path d="${icons[name]}"/></svg>`;
  }
  function button(parent, name, label, action) {
    const node = element(parent, "button", "fp-button");
    node.type = "button";
    if (name) icon(node, name, label);
    else node.textContent = label;
    node.onclick = action;
    return node;
  }
  function slider(parent, className, label) {
    const input = element(parent, "input", className);
    input.type = "range";
    input.min = 0;
    input.max = 100;
    input.value = 0;
    input.setAttribute("aria-label", label);
    return input;
  }

  function mount(controller, box, video, hls, signal) {
    const { blendTimeline, formatTimelineTime: time, qualityLabel, qualityHeight } = global.FeedlrPlayer;
    const on = (node, event, handler) => node.addEventListener(event, handler, { signal });
    const mobile = controller.deviceVolume;
    box.className = "feedlr-stage";
    const bar = element(box, "div", "feedlr-controls");
    const panel = element(box, "div", "feedlr-panel");
    panel.setAttribute("role", "dialog");
    panel.hidden = true;
    const chip = element(box, "div", "fp-chip");
    chip.setAttribute("role", "status");
    chip.hidden = true;
    chip.textContent = "Buffering…";
    box.classList.toggle("fp-touch", mobile);
    const rail = element(bar, "div", "fp-rail");
    const markers = element(rail, "div", "fp-markers");
    const seek = slider(rail, "feedlr-seek", "Seek");
    seek.step = "any";
    const bubble = element(rail, "div", "fp-preview");
    bubble.hidden = true;
    const image = element(bubble, "div", "fp-image");
    const stamp = element(bubble, "span", "fp-stamp");
    const row = element(bar, "div", "fp-row");
    const toggle = () => video.paused ? controller.playVideo() : controller.pauseVideo();
    const transport = mobile ? element(bar, "div", "fp-transport") : row;
    if (mobile) button(transport, "rewind", "Back 10 seconds", () => controller.seekBy(-10));
    const play = button(transport, "play", "Play", toggle);
    if (mobile) button(transport, "forward", "Forward 10 seconds", () => controller.seekBy(10));
    const volume = slider(row, "fp-volume", "Volume");
    volume.hidden = mobile;
    volume.oninput = () => { video.muted = false; controller.setVolume(Number(volume.value)); };
    const clock = element(row, "span", "fp-clock");
    const live = button(row, null, "Live", () => controller.seekTo(hls?.liveSyncPosition ?? end));
    live.classList.add("fp-live");
    const chapters = button(row, "chapters", "Chapters", () => show("Chapters", chapters));
    const chapter = element(chapters, "span", "fp-chapter");
    element(row, "div", "fp-space");
    const speed = button(row, null, "1×", () => show("Playback speed", speed));
    speed.classList.add("fp-speed");
    const settings = button(row, "settings", "More settings", () => show("Settings", settings));
    if (document.pictureInPictureEnabled && !controller.audioOnly && !mobile) {
      const pip = button(row, "pip", "Picture-in-Picture", pictureInPicture);
      pip.classList.add("fp-pip");
    }
    const screen = button(row, "expand", "Full screen", fullscreen);
    const api = `/api/videos/${encodeURIComponent(controller.options.video)}`;
    let items = [], start = 0, end = 0, dragging = false, opener;
    let idle, waiting, tap, lastTap = 0;

    function reveal() {
      box.classList.remove("fp-idle");
      if (mobile) clearTimeout(tap);
      clearTimeout(idle);
      if (!video.paused && panel.hidden && !dragging) idle = setTimeout(() => {
        if (!bar.matches(":focus-visible, :has(:focus-visible)")) box.classList.add("fp-idle");
      }, 3500);
    }
    async function fullscreen() {
      try {
        if (document.fullscreenElement) await document.exitFullscreen();
        else if (box.requestFullscreen) await (box.closest(".playback-video") ?? box).requestFullscreen();
        else video.webkitEnterFullscreen();
      } catch { controller.notice("Fullscreen is unavailable"); }
    }
    async function pictureInPicture() {
      try {
        if (document.pictureInPictureElement) await document.exitPictureInPicture();
        else await video.requestPictureInPicture();
      } catch { controller.notice("Picture-in-Picture is unavailable"); }
    }
    function close() {
      panel.hidden = true;
      panel.replaceChildren();
      opener?.focus({ preventScroll: true });
      reveal();
    }
    function show(title, anchor) {
      if (!panel.hidden && anchor && anchor === opener) { close(); return; }
      if (anchor) opener = anchor;
      panel.hidden = false;
      panel.setAttribute("aria-label", title);
      panel.replaceChildren();
      reveal();
      const header = element(panel, "div", "fp-panel-title");
      if (title !== "Settings" && opener === settings) button(header, "back", "Back", () => show("Settings"));
      element(header, "strong", "", title);
      button(header, "close", "Close panel", close);
      const choose = (label, action, selected, detail) => {
        const b = button(panel, null, "", () => { close(); action(); });
        if (selected) b.setAttribute("aria-current", "true");
        element(b, "span", "fp-label", label);
        if (detail) element(b, "span", "fp-detail", detail);
        return b;
      };
      const option = (name, value) => {
        const b = button(panel, null, name, () => show(name));
        element(b, "span", "fp-detail", `${value}  ›`);
      };
      const active = hls?.levels[hls.autoLevelEnabled ? hls.currentLevel : hls.manualLevel];
      const height = active && qualityHeight(active);
      const tracks = controller.audioOnly ? controller.audioTracks : hls?.audioTracks ?? [];
      const selected = controller.audioOnly ? tracks.findIndex(t => t.name === controller.selectedAudio?.name && t.lang === controller.selectedAudio?.lang) : hls?.audioTrack;
      switch (title) {
        case "Settings":
          if (tracks.length > 1) option("Audio", tracks[selected]?.name ?? "");
          option("Quality", controller.audioOnly ? "Audio only" : `${!hls || hls.autoLevelEnabled ? "Auto " : ""}${height ? qualityLabel(height) : ""}`);
          if (!speed.offsetWidth) option("Playback speed", video.playbackRate === 1 ? "Normal" : `${video.playbackRate}×`);
          if (document.pictureInPictureEnabled && !controller.audioOnly && !row.querySelector(".fp-pip")?.offsetWidth) choose("Picture-in-Picture", pictureInPicture);
          choose("Use YouTube player", () => controller.switchPlayer("iframe", controller.snapshot(), "manual_switch"));
          break;
        case "Quality":
          choose("Auto", () => controller.selectQuality("auto"), !controller.audioOnly && (!hls || hls.autoLevelEnabled));
          if (hls) for (const h of controller.availableQualities) {
            const fps = hls.levels.findLast(level => qualityHeight(level) === h)?.frameRate;
            choose(qualityLabel(h), () => controller.selectQuality(String(h)), !hls.autoLevelEnabled && height === h, fps > 30 ? `${Math.round(fps)} fps` : "");
          }
          choose("Audio only", () => controller.selectQuality("audio"), controller.audioOnly);
          break;
        case "Playback speed":
          for (const rate of [0.25, 0.5, 0.75, 1, 1.25, 1.5, 1.75, 2]) {
            choose(rate === 1 ? "Normal" : `${rate}×`, () => { video.playbackRate = rate; }, video.playbackRate === rate);
          }
          break;
        case "Audio":
          tracks.forEach((track, index) => choose(track.name || track.lang, () => {
            if (index !== selected) controller.selectAudio(track);
          }, index === selected));
          break;
        case "Chapters":
          for (const item of items) {
            const b = choose(item.title, () => controller.seekTo(item.start), item === at(video.currentTime), time(item.start));
            const thumb = element(b, "div", "fp-image");
            preview(thumb, item.start);
          }
          break;
      }
      const focus = panel.querySelector("[aria-current]") || panel.querySelector(":scope > button");
      focus?.focus({ preventScroll: true });
      focus?.scrollIntoView({ block: "nearest" });
    }
    const at = seconds => items.find(item => item.start <= seconds && seconds < item.end);
    function preview(node, seconds) {
      const board = controller.storyboard;
      const interval = board && (board.interval || (board.duration || video.duration) / board.count);
      node.hidden = true;
      if (Number.isFinite(interval) && interval > 0 && board.count && board.rows && board.columns) {
        const frame = Math.min(board.count - 1, Math.floor(seconds / interval));
        const sheet = Math.floor(frame / (board.rows * board.columns));
        const x = frame % board.columns, y = Math.floor(frame / board.columns) % board.rows;
        node.style.backgroundImage = `url(${api}/storyboards/${sheet}/thumbnail)`;
        node.style.backgroundSize = `${board.columns * 100}% ${board.rows * 100}%`;
        node.style.backgroundPosition = `${100 * x / Math.max(1, board.columns - 1)}% ${100 * y / Math.max(1, board.rows - 1)}%`;
        node.hidden = false;
      } else {
        const index = at(seconds)?.chapterIndex;
        if (controller.chapters[index]?.thumbnails?.length) {
          node.style.backgroundImage = `url(${api}/chapters/${index}/thumbnail)`;
          node.hidden = false;
        }
      }
    }
    function setData(chapters, segments) {
      items = controller.live ? [] : blendTimeline(chapters, segments, video.duration);
      markers.replaceChildren();
      for (const item of items) {
        const marker = element(markers, "span", item.sponsor ? "fp-sponsor" : "");
        marker.style.left = `${100 * item.start / video.duration}%`;
        marker.style.width = `${100 * (item.end - item.start) / video.duration}%`;
      }
      update();
    }
    function update() {
      [start, end] = global.FeedlrPlayer.playbackWindow(video, hls, controller.live);
      if (!Number.isFinite(end)) end = 0;
      seek.disabled = end <= start;
      seek.min = start;
      seek.max = end;
      if (!dragging) seek.value = video.currentTime;
      const position = Number(seek.value);
      const percent = value => `${Math.min(100, Math.max(0, 100 * (value - start) / (end - start || 1)))}%`;
      rail.style.setProperty("--played", percent(position));
      const buffered = video.buffered;
      rail.style.setProperty("--buffered", percent(buffered.length ? buffered.end(buffered.length - 1) : 0));
      const atEdge = (hls?.liveSyncPosition ?? end) - position < 5;
      clock.hidden = controller.live && atEdge;
      clock.textContent = controller.live ? `−${time(end - position)}` : `${time(position)} / ${time(end)}`;
      seek.setAttribute("aria-valuetext", clock.textContent);
      live.hidden = !controller.live;
      live.classList.toggle("at-edge", atEdge);
      live.textContent = atEdge ? "Live" : "Go live";
      chapters.hidden = !items.length;
      chapter.textContent = at(position)?.title || "Chapters";
      chapters.setAttribute("aria-label", chapter.textContent === "Chapters" ? "Chapters" : `Chapters: ${chapter.textContent}`);
      if (video.paused) icon(play, "play", "Play"); else icon(play, "pause", "Pause");
      speed.textContent = `${video.playbackRate}×`;
      speed.setAttribute("aria-label", `Playback speed: ${speed.textContent}`);
      volume.value = video.muted ? 0 : video.volume * 100;
    }
    function previewAt(seconds) {
      bubble.hidden = false;
      bubble.style.left = `clamp(90px, ${100 * (seconds - start) / (end - start || 1)}%, 100% - 90px)`;
      stamp.textContent = [controller.live ? `−${time(end - seconds)}` : time(seconds), at(seconds)?.title].filter(Boolean).join(" · ");
      preview(image, seconds);
    }
    if (!mobile) on(seek, "pointermove", event => {
      if (event.pointerType === "touch") return;
      const rect = seek.getBoundingClientRect();
      if (end > start) previewAt(start + Math.max(0, Math.min(1, (event.clientX - rect.left) / rect.width)) * (end - start));
    });
    on(seek, "pointerleave", () => { if (!dragging) bubble.hidden = true; });
    on(seek, "input", () => { dragging = true; reveal(); update(); previewAt(Number(seek.value)); });
    on(seek, "change", () => { controller.seekTo(Number(seek.value)); dragging = false; bubble.hidden = true; reveal(); });
    on(seek, "pointercancel", () => { dragging = false; bubble.hidden = true; update(); reveal(); });
    on(document, "keydown", event => {
      if (!event.altKey && !event.metaKey && !event.ctrlKey && (event.key === "Tab" || box.contains(event.target))) reveal();
      if (event.key === "Escape" && !panel.hidden) { event.preventDefault(); close(); }
      if (event.target === seek && [" ", "Enter"].includes(event.key)) { event.preventDefault(); toggle(); }
    });
    function updateFullscreen() {
      if (document.fullscreenElement) icon(screen, "shrink", "Exit full screen"); else icon(screen, "expand", "Full screen");
    }
    updateFullscreen();
    on(document, "fullscreenchange", updateFullscreen);
    // Returning to a workspace can replay the last pointer position and focus.
    if (!mobile) {
      let x, y;
      on(box, "pointermove", event => {
        if (event.pointerType === "touch") return;
        const moved = x === undefined ? event.movementX || event.movementY : x !== event.clientX || y !== event.clientY;
        x = event.clientX;
        y = event.clientY;
        if (moved) reveal();
      });
      on(box, "pointerdown", reveal);
    }
    on(video, "click", event => {
      if (!panel.hidden) { close(); return; }
      if (!mobile) {
        clearTimeout(tap);
        if (event.detail === 2) fullscreen(); else tap = setTimeout(toggle, 220);
      } else {
        if (event.timeStamp - lastTap < 330 && lastTap) {
          clearTimeout(tap);
          controller.seekBy(event.offsetX < video.clientWidth / 2 ? -10 : 10);
          lastTap = 0;
          reveal();
        } else {
          lastTap = event.timeStamp;
          // Don't put a button under the second tap of a double-tap seek.
          clearTimeout(idle);
          tap = setTimeout(() => {
            if (box.classList.contains("fp-idle")) reveal();
            else box.classList.add("fp-idle");
          }, 330);
        }
      }
    });
    on(video, "durationchange", () => setData(controller.chapters, controller.options.segments));
    function clearWaiting() {
      clearTimeout(waiting);
      chip.hidden = true;
    }
    for (const event of ["timeupdate", "volumechange", "progress", "seeked", "ratechange"]) on(video, event, update);
    for (const event of ["play", "pause", "playing", "seeking", "ended"]) on(video, event, () => {
      clearWaiting();
      if (!box.classList.contains("fp-idle") || event === "ended") reveal();
      update();
    });
    // A seek can finish without another playing event. The media clock wins.
    on(video, "timeupdate", () => { if (!video.seeking && video.readyState >= 3) clearWaiting(); });
    on(video, "canplay", clearWaiting);
    on(video, "waiting", () => {
      clearTimeout(waiting);
      waiting = setTimeout(() => { chip.hidden = video.paused || video.ended || video.readyState >= 3; }, 600);
    });
    if (navigator.mediaSession && global.MediaMetadata) {
      navigator.mediaSession.metadata = new MediaMetadata({ title: controller.options.title, artist: controller.options.channelTitle,
        artwork: [{ src: `/thumb/video/${encodeURIComponent(controller.options.video)}/maxresdefault` }] });
    }
    return { setData, reveal, destroy() {
      clearTimeout(idle);
      clearTimeout(waiting);
      clearTimeout(tap);
      if (navigator.mediaSession) navigator.mediaSession.metadata = null;
    } };
  }
  global.FeedlrControls = { mount };
})(window);
