import { beginAuth } from '../auth';
import { markSvg } from '../logo';

interface Provider { id: string; name: string; }

async function fetchProviders(): Promise<Provider[]> {
  const res = await fetch('/auth/providers');
  if (!res.ok) throw new Error('Failed to load providers');
  return res.json();
}

export function loginView(): HTMLElement {
  const wrap = document.createElement('div');
  wrap.style.cssText =
    'max-width:380px;margin:100px auto;padding:40px 32px;font-family:system-ui,sans-serif;text-align:center;' +
    'background:var(--surface);border-radius:12px;box-shadow:0 4px 24px var(--shadow)';

  wrap.innerHTML = `
    <div style="display:flex;justify-content:center;margin-bottom:20px">${markSvg(96, 'outline')}</div>
    <h1 style="font-size:1.75rem;font-weight:700;margin:0 0 6px;color:var(--text);letter-spacing:-0.02em">pentaflake</h1>
    <p style="color:var(--muted);margin:0 0 28px;font-size:0.9rem">Publish your Obsidian notes</p>
    <div id="provider-btns"></div>
    <p id="err-msg" style="color:var(--danger);margin-top:16px;display:none;font-size:0.875rem"></p>
  `;

  const btnsWrap = wrap.querySelector('#provider-btns') as HTMLElement;
  const errEl = wrap.querySelector('#err-msg') as HTMLElement;

  fetchProviders().then(providers => {
    btnsWrap.innerHTML = '';
    for (const p of providers) {
      const btn = document.createElement('button');
      btn.textContent = p.name;
      btn.style.cssText =
        'display:block;width:100%;padding:11px 24px;background:var(--accent);color:var(--on-accent);border:none;border-radius:8px;' +
        'font-size:0.95rem;font-weight:500;cursor:pointer;transition:background 0.15s;letter-spacing:0.01em;margin-bottom:10px';
      btn.addEventListener('mouseenter', () => { btn.style.filter = 'brightness(1.12)'; });
      btn.addEventListener('mouseleave', () => { btn.style.filter = ''; });
      btn.addEventListener('click', async () => {
        try {
          errEl.style.display = 'none';
          await beginAuth(p.id);
        } catch (e: unknown) {
          errEl.textContent = e instanceof Error ? e.message : String(e);
          errEl.style.display = 'block';
        }
      });
      btnsWrap.appendChild(btn);
    }
  }).catch(e => {
    errEl.textContent = e instanceof Error ? e.message : String(e);
    errEl.style.display = 'block';
  });

  return wrap;
}
