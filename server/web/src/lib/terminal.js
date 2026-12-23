// Minimal ANSI/VT terminal model for the operator terminal. Supports CR/LF/BS,
// basic CSI (erase, cursor movement, SGR 16 colors) and a bounded scrollback.
// Not a complete VT100: alternate screen, mouse reporting and graphics are out
// of scope.

const ESC = '\x1b';
const DEFAULT_MAX_LINES = 5000;
const RENDER_TAIL_LINES = 2000;

const FG = [
  '#3a3a3a', '#e06c75', '#98c379', '#e5c07b', '#61afef', '#c678dd', '#56b6c2', '#d0d0d0',
  '#5c6370', '#ff7b86', '#b5e890', '#ffe08a', '#7cc4ff', '#e29bf0', '#7fe0ea', '#ffffff',
];
const BG = [
  '#000000', '#5c2626', '#2f5e2f', '#5c4b1f', '#1f3f66', '#4b2a66', '#1f555c', '#4a4a4a',
  '#2a2a2a', '#7a3232', '#3f7a3f', '#7a642a', '#2a5388', '#633888', '#2a717a', '#6a6a6a',
];

function newLine() {
  return { ch: [], st: [] };
}

function newStyle() {
  return { fg: -1, bg: -1, b: false };
}

function styleKey(s) {
  return `${s.fg},${s.bg},${s.b ? 1 : 0}`;
}

function escapeHtml(ch) {
  if (ch === '&') return '&amp;';
  if (ch === '<') return '&lt;';
  if (ch === '>') return '&gt;';
  return ch;
}

function clamp(v, lo, hi) {
  return Math.max(lo, Math.min(hi, v));
}

export class TerminalModel {
  constructor({ maxLines = DEFAULT_MAX_LINES, rows = 40 } = {}) {
    this.maxLines = maxLines;
    this.rows = rows;
    this.lines = [newLine()];
    this.row = 0;
    this.col = 0;
    this.style = newStyle();
    this.pending = '';
    this.escState = 0; // 0 normal, 1 after ESC, 2 CSI
    this.csi = '';
    this.dirty = true;
  }

  reset() {
    this.lines = [newLine()];
    this.row = 0;
    this.col = 0;
    this.style = newStyle();
    this.pending = '';
    this.escState = 0;
    this.csi = '';
    this.dirty = true;
  }

  clear() {
    this.lines = [newLine()];
    this.row = 0;
    this.col = 0;
    this.dirty = true;
  }

  ensureRow(row) {
    while (this.lines.length <= row) this.lines.push(newLine());
  }

  putChar(ch) {
    if (ch === '\n') {
      this.row++;
      this.col = 0;
      this.ensureRow(this.row);
      this.trim();
      return;
    }
    if (ch === '\r') {
      this.col = 0;
      return;
    }
    if (ch === '\b') {
      if (this.col > 0) this.col--;
      return;
    }
    if (ch === '\t') {
      this.col = (Math.floor(this.col / 8) + 1) * 8;
      return;
    }
    if (ch === '\x07') return;
    if (ch < ' ') return;
    this.ensureRow(this.row);
    const line = this.lines[this.row];
    while (line.ch.length < this.col) {
      line.ch.push(' ');
      line.st.push('');
    }
    const key = styleKey(this.style);
    if (this.col < line.ch.length) {
      line.ch[this.col] = ch;
      line.st[this.col] = key;
    } else {
      line.ch.push(ch);
      line.st.push(key);
    }
    this.col++;
  }

  trim() {
    if (this.lines.length > this.maxLines) {
      const drop = this.lines.length - this.maxLines;
      this.lines.splice(0, drop);
      this.row = Math.max(0, this.row - drop);
    }
  }

  eraseLine(line, from, to) {
    if (!line) return;
    const end = Math.min(to, line.ch.length);
    for (let i = Math.max(0, from); i < end; i++) {
      line.ch[i] = ' ';
      line.st[i] = '';
    }
  }

  handleSGR(params) {
    const nums = params === '' ? [0] : params.split(';').map((p) => parseInt(p, 10) || 0);
    for (let i = 0; i < nums.length; i++) {
      const n = nums[i];
      if (n === 0) this.style = newStyle();
      else if (n === 1) this.style.b = true;
      else if (n === 22) this.style.b = false;
      else if (n >= 30 && n <= 37) this.style.fg = n - 30;
      else if (n === 39) this.style.fg = -1;
      else if (n >= 90 && n <= 97) this.style.fg = n - 90 + 8;
      else if (n >= 40 && n <= 47) this.style.bg = n - 40;
      else if (n === 49) this.style.bg = -1;
      else if (n >= 100 && n <= 107) this.style.bg = n - 100 + 8;
      else if (n === 38 || n === 48) {
        // Extended color: consume 38;5;n or 38;2;r;g;b conservatively.
        const mode = nums[i + 1];
        if (mode === 5) i += 2;
        else if (mode === 2) i += 4;
      }
    }
  }

  handleCSI(final) {
    const raw = this.csi;
    const params = raw.replace(/^[?>!]/, '');
    const nums = params === '' ? [] : params.split(';').map((p) => parseInt(p, 10) || 0);
    const n = nums[0] || 1;
    switch (final) {
      case 'm':
        this.handleSGR(params);
        break;
      case 'K': {
        const line = this.lines[this.row];
        const mode = nums[0] || 0;
        if (mode === 0) this.eraseLine(line, this.col, Infinity);
        else if (mode === 1) this.eraseLine(line, 0, this.col + 1);
        else if (mode === 2) this.eraseLine(line, 0, Infinity);
        break;
      }
      case 'J': {
        const mode = nums[0] || 0;
        if (mode === 0) {
          this.eraseLine(this.lines[this.row], this.col, Infinity);
          this.lines = this.lines.slice(0, this.row + 1);
        } else if (mode === 1) {
          for (let r = 0; r < this.row; r++) this.eraseLine(this.lines[r], 0, Infinity);
          this.eraseLine(this.lines[this.row], 0, this.col + 1);
        } else if (mode === 2) {
          this.lines = [newLine()];
          this.row = 0;
          this.col = 0;
        }
        break;
      }
      case 'H':
      case 'f': {
        const r = (nums[0] || 1) - 1;
        const c = (nums[1] || 1) - 1;
        const base = Math.max(0, this.lines.length - this.rows);
        this.row = clamp(base + r, 0, Math.max(0, this.lines.length - 1));
        this.col = Math.max(0, c);
        break;
      }
      case 'A':
        this.row = Math.max(0, this.row - n);
        break;
      case 'B':
        this.row = Math.min(this.lines.length - 1, this.row + n);
        break;
      case 'C':
        this.col += n;
        break;
      case 'D':
        this.col = Math.max(0, this.col - n);
        break;
      case 'G':
        this.col = Math.max(0, n - 1);
        break;
      case 'd': {
        const base = Math.max(0, this.lines.length - this.rows);
        this.row = clamp(base + n - 1, 0, Math.max(0, this.lines.length - 1));
        break;
      }
      case 'X': {
        const line = this.lines[this.row];
        if (line) this.eraseLine(line, this.col, this.col + n);
        break;
      }
      case 'P': {
        const line = this.lines[this.row];
        if (line) {
          line.ch.splice(this.col, n);
          line.st.splice(this.col, n);
        }
        break;
      }
      case 'L':
      case 'M': {
        if (final === 'L') {
          for (let i = 0; i < n; i++) this.lines.splice(this.row, 0, newLine());
        } else {
          this.lines.splice(this.row, n);
          if (this.lines.length === 0) this.lines = [newLine()];
          this.row = Math.min(this.row, this.lines.length - 1);
        }
        return;
      }
      default:
        break;
    }
  }

  feedChar(ch) {
    if (this.escState === 0) {
      if (ch === ESC) {
        this.escState = 1;
        return;
      }
      this.putChar(ch);
      return;
    }
    if (this.escState === 1) {
      if (ch === '[') {
        this.escState = 2;
        this.csi = '';
        return;
      }
      if (ch === ']' || ch === 'P' || ch === 'X' || ch === '^' || ch === '_') {
        // String-terminated sequence: swallow until BEL/ST.
        this.escState = 3;
        return;
      }
      if (ch === '(' || ch === ')') {
        this.escState = 4;
        return;
      }
      // Two-byte escape (e.g. ESC =, ESC >, ESC 7/8): ignore.
      this.escState = 0;
      return;
    }
    if (this.escState === 2) {
      if (ch >= '@' && ch <= '~') {
        this.handleCSI(ch);
        this.escState = 0;
      } else if (this.csi.length < 64) {
        this.csi += ch;
      }
      return;
    }
    if (this.escState === 3) {
      if (ch === '\x07' || ch === ESC) this.escState = 0;
      return;
    }
    if (this.escState === 4) {
      this.escState = 0;
    }
  }

  write(text) {
    if (!text) return false;
    this.dirty = true;
    for (const ch of text) this.feedChar(ch);
    return true;
  }

  renderHtml() {
    const start = Math.max(0, this.lines.length - RENDER_TAIL_LINES);
    const out = [];
    for (let r = start; r < this.lines.length; r++) {
      const line = this.lines[r];
      const cursor = r === this.row ? this.col : -1;
      let html = '';
      let runKey = null;
      let runText = '';
      const flush = () => {
        if (runText) {
          html += applyStyle(runText, runKey);
          runText = '';
        }
      };
      const maxLen = cursor >= 0 ? Math.max(line.ch.length, cursor + 1) : line.ch.length;
      for (let i = 0; i < maxLen; i++) {
        if (i === cursor) {
          flush();
          const cell = i < line.ch.length ? line.ch[i] : ' ';
          html += `<span class="term-cursor">${escapeHtml(cell)}</span>`;
          continue;
        }
        const ch = i < line.ch.length ? line.ch[i] : ' ';
        const key = line.st[i] || '-1,-1,0';
        if (key !== runKey) {
          flush();
          runKey = key;
        }
        runText += escapeHtml(ch);
      }
      flush();
      out.push(html);
    }
    return out.join('\n');
  }
}

function applyStyle(text, key) {
  if (!key || key === '-1,-1,0') return text;
  const [fg, bg, b] = key.split(',').map(Number);
  let style = '';
  if (fg >= 0) style += `color:${FG[fg] || FG[7]};`;
  if (bg >= 0) style += `background:${BG[bg] || BG[0]};`;
  if (b) style += 'font-weight:700;';
  return style ? `<span style="${style}">${text}</span>` : text;
}

// Per-device terminal session state kept across tab switches and reloads.
// The screen buffer and command history are cleared only by an explicit clear.
const models = new Map();
const histories = new Map();
const MAX_LOG_CHARS = 200000;
const MAX_HISTORY = 500;
const logKey = (id) => `droidmux-term-log:${id}`;
const histKey = (id) => `droidmux-term-hist:${id}`;

export function terminalSession(deviceId) {
  let model = models.get(deviceId);
  if (!model) {
    model = new TerminalModel();
    try {
      const saved = sessionStorage.getItem(logKey(deviceId));
      if (saved) model.write(saved);
    } catch (_) {
      /* storage unavailable */
    }
    models.set(deviceId, model);
  }
  let history = histories.get(deviceId);
  if (!history) {
    history = [];
    try {
      const raw = sessionStorage.getItem(histKey(deviceId));
      if (raw) {
        const parsed = JSON.parse(raw);
        if (Array.isArray(parsed)) history = parsed.slice(-MAX_HISTORY);
      }
    } catch (_) {
      /* ignore corrupt storage */
    }
    histories.set(deviceId, history);
  }
  return { model, history };
}

export function appendTerminalLog(deviceId, text) {
  if (!text) return;
  try {
    let saved = sessionStorage.getItem(logKey(deviceId)) || '';
    saved += text;
    if (saved.length > MAX_LOG_CHARS) saved = saved.slice(saved.length - MAX_LOG_CHARS);
    sessionStorage.setItem(logKey(deviceId), saved);
  } catch (_) {
    /* storage unavailable */
  }
}

export function recordTerminalHistory(deviceId, line) {
  if (!line) return;
  const { history } = terminalSession(deviceId);
  if (history[history.length - 1] === line) return;
  history.push(line);
  if (history.length > MAX_HISTORY) history.splice(0, history.length - MAX_HISTORY);
  try {
    sessionStorage.setItem(histKey(deviceId), JSON.stringify(history));
  } catch (_) {
    /* storage unavailable */
  }
}

export function clearTerminalSession(deviceId) {
  const model = models.get(deviceId);
  if (model) model.clear();
  const history = histories.get(deviceId);
  if (history) history.length = 0;
  try {
    sessionStorage.removeItem(logKey(deviceId));
    sessionStorage.removeItem(histKey(deviceId));
  } catch (_) {
    /* storage unavailable */
  }
}
