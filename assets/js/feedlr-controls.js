/* The media element owns the clock. Changing tracks must not replace it. */
(function (global) {
  "use strict";

  const icons = {
    play: "M6 4v16l13-8z",
    pause: "M6 4h4v16H6zM14 4h4v16h-4z",
    sound: "M3 9h4l5-4v14l-5-4H3zM16 9q3 3 0 6M19 6q6 6 0 12",
    muted: "M3 9h4l5-4v14l-5-4H3zM16 9l6 6m0-6-6 6",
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
    chip.hidden = true;
    const heading = element(bar, "div", "fp-heading");
    element(heading, "span", "fp-channel", controller.options.channelTitle);
    element(heading, "strong", "fp-title", controller.options.title);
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
    const play = button(row, "play", "Play", toggle);
    const clock = element(row, "span", "fp-clock");
    const live = button(row, null, "Live", () => controller.seekTo(hls?.liveSyncPosition ?? end));
    live.classList.add("fp-live");
    const chapters = button(row, "chapters", "Chapters", () => show("Chapters", chapters));
    const chapter = element(chapters, "span", "fp-chapter");
    element(row, "div", "fp-space");
    let lastVolume = video.volume || 1;
    const mute = button(row, "sound", "Mute", () => {
      video.muted = video.volume > 0 && !video.muted;
      if (!video.volume) controller.setVolume(lastVolume * 100);
    });
    const volume = slider(row, "fp-volume", "Volume");
    mute.hidden = volume.hidden = mobile;
    volume.oninput = () => { video.muted = false; controller.setVolume(Number(volume.value)); };
    const settings = button(row, "settings", "More settings", () => show("Settings", settings));
    const screen = button(row, "expand", "Full screen", fullscreen);
    const api = `/api/videos/${encodeURIComponent(controller.options.video)}`;
    let items = [], start = 0, end = 0, dragging = false, opener;
    let idle, waiting, tap, lastTap = 0;

    function reveal() {
      box.classList.remove("fp-idle");
      clearTimeout(idle);
      if (!video.paused && panel.hidden && !dragging) idle = setTimeout(() => {
        if (!bar.matches(":focus-visible, :has(:focus-visible)")) box.classList.add("fp-idle");
      }, 3500);
    }
    async function fullscreen() {
      try {
        if (document.fullscreenElement) await document.exitFullscreen();
        else if (box.requestFullscreen) await (box.closest(".playback-video-stage") ?? box).requestFullscreen();
        else video.webkitEnterFullscreen();
      } catch { controller.notice("Fullscreen is unavailable"); }
    }
    function close() {
      panel.hidden = true;
      panel.replaceChildren();
      opener?.focus({ preventScroll: true });
      reveal();
    }
    function show(title, anchor) {
      if (!panel.hidden && anchor) { close(); return; }
      if (anchor) opener = anchor;
      panel.hidden = false;
      panel.setAttribute("aria-label", title);
      panel.replaceChildren();
      reveal();
      const header = element(panel, "div", "fp-panel-title");
      if (title !== "Settings" && opener === settings) button(header, "back", "Back", () => show("Settings"));
      element(header, "strong", "", title);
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
          if (items.length) option("Chapters", "");
          if (tracks.length > 1) option("Audio", tracks[selected]?.name ?? "");
          option("Quality", controller.audioOnly ? "Audio only" : `${!hls || hls.autoLevelEnabled ? "Auto " : ""}${height ? qualityLabel(height) : ""}`);
          option("Playback speed", `${video.playbackRate}×`);
          if (document.pictureInPictureEnabled && !controller.audioOnly) choose("Picture-in-Picture", async () => {
            try {
              if (document.pictureInPictureElement) await document.exitPictureInPicture();
              else await video.requestPictureInPicture();
            } catch { controller.notice("Picture-in-Picture is unavailable"); }
          });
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
      node.hidden = true;
      if (board?.interval > 0 && board.count && board.rows && board.columns) {
        const frame = Math.min(board.count - 1, Math.floor(seconds / board.interval));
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
      clock.textContent = controller.live ? `−${time(end - position)}` : `${time(position)} / ${time(end)}`;
      seek.setAttribute("aria-valuetext", clock.textContent);
      live.hidden = !controller.live;
      live.classList.toggle("at-edge", end - position < 20);
      chapters.hidden = !items.length;
      chapter.textContent = at(position)?.title || "Chapters";
      if (video.paused) icon(play, "play", "Play"); else icon(play, "pause", "Pause");
      if (video.muted || !video.volume) icon(mute, "muted", "Unmute"); else icon(mute, "sound", "Mute");
      if (video.volume > 0) lastVolume = video.volume;
      volume.value = video.muted ? 0 : video.volume * 100;
    }
    function previewAt(seconds) {
      bubble.hidden = false;
      bubble.style.left = `clamp(90px, ${100 * (seconds - start) / (end - start || 1)}%, 100% - 90px)`;
      stamp.textContent = [controller.live ? `−${time(end - seconds)}` : time(seconds), at(seconds)?.title].filter(Boolean).join(" · ");
      preview(image, seconds);
    }
    on(seek, "pointermove", event => {
      const rect = seek.getBoundingClientRect();
      if (end > start) previewAt(start + Math.max(0, Math.min(1, (event.clientX - rect.left) / rect.width)) * (end - start));
    });
    on(seek, "pointerleave", () => { if (!dragging) bubble.hidden = true; });
    on(seek, "input", () => { dragging = true; reveal(); update(); previewAt(Number(seek.value)); });
    on(seek, "change", () => { controller.seekTo(Number(seek.value)); dragging = false; bubble.hidden = true; reveal(); });
    on(seek, "pointercancel", () => { dragging = false; bubble.hidden = true; update(); reveal(); });
    on(document, "keydown", event => {
      if (event.key === "Escape" && !panel.hidden) { event.preventDefault(); close(); }
      if (event.target === seek && [" ", "Enter"].includes(event.key)) { event.preventDefault(); toggle(); }
    });
    on(document, "fullscreenchange", () => {
      if (document.fullscreenElement) icon(screen, "shrink", "Exit full screen"); else icon(screen, "expand", "Full screen");
    });
    on(box, "pointermove", reveal);
    on(box, "focusin", reveal);
    on(video, "click", event => {
      if (!panel.hidden) { close(); return; }
      if (!mobile) {
        clearTimeout(tap);
        if (event.detail === 2) fullscreen(); else tap = setTimeout(toggle, 220);
      } else {
        if (event.timeStamp - lastTap < 330 && lastTap) {
          controller.seekBy(event.offsetX < video.clientWidth / 2 ? -10 : 10);
          lastTap = 0;
        } else lastTap = event.timeStamp;
        reveal();
      }
    });
    on(video, "durationchange", () => setData(controller.chapters, controller.options.segments));
    for (const event of ["timeupdate", "volumechange", "progress", "seeked"]) on(video, event, update);
    for (const event of ["play", "pause", "playing", "seeking"]) on(video, event, () => {
      clearTimeout(waiting);
      chip.hidden = true;
      reveal();
      update();
    });
    on(video, "waiting", () => {
      clearTimeout(waiting);
      waiting = setTimeout(() => { chip.textContent = "Buffering…"; chip.hidden = false; }, 600);
    });
    if (navigator.mediaSession && global.MediaMetadata) {
      navigator.mediaSession.metadata = new MediaMetadata({ title: controller.options.title, artist: controller.options.channelTitle,
        artwork: [{ src: `/thumb/video/${encodeURIComponent(controller.options.video)}/maxresdefault` }] });
    }
    return { setData, destroy() {
      clearTimeout(idle);
      clearTimeout(waiting);
      clearTimeout(tap);
      if (navigator.mediaSession) navigator.mediaSession.metadata = null;
    } };
  }
  global.FeedlrControls = { mount };
})(window);
