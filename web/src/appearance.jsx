import React, { useId, useLayoutEffect, useState } from 'react';
import { t } from './i18n.js';

const TEMPLATES = [
  ['orange', '橘黄'],
  ['blue', '天青蓝'],
  ['green', '翡翠绿'],
  ['purple', '葡萄紫'],
];

const STORAGE_KEY = 'keymaster-cli-appearance';
const DEFAULT_APPEARANCE = { mode: 'system', accent: 'orange' };

function readAppearance() {
  try {
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY));
    return {
      mode: ['system', 'light', 'dark'].includes(saved?.mode) ? saved.mode : DEFAULT_APPEARANCE.mode,
      accent: TEMPLATES.some(([id]) => id === saved?.accent) ? saved.accent : DEFAULT_APPEARANCE.accent,
    };
  } catch {
    return DEFAULT_APPEARANCE;
  }
}

export function useAppearance() {
  const [appearance, setAppearance] = useState(readAppearance);
  const { mode, accent } = appearance;
  useLayoutEffect(() => {
    const root = document.documentElement;
    const system = window.matchMedia('(prefers-color-scheme: dark)');
    const apply = () => {
      const resolved = mode === 'system' ? (system.matches ? 'dark' : 'light') : mode;
      root.dataset.theme = resolved;
      root.style.colorScheme = resolved;
      root.dataset.accent = accent;
    };
    apply();
    if (mode === 'system') {
      system.addEventListener('change', apply);
      return () => system.removeEventListener('change', apply);
    }
  }, [mode, accent]);

  function updateAppearance(patch) {
    const next = { ...appearance, ...patch };
    setAppearance(next);
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify(next));
    } catch (error) {
      if (import.meta.env.DEV) console.error('保存外观偏好失败', error);
    }
  }

  return [appearance, updateAppearance];
}

export function AppearanceSettings({ appearance, onChange }) {
  const modeId = useId();
  const name = useId();
  return (
    <section className="card" aria-labelledby={name}>
      <h2 id={name}>{t('外观')}</h2>
      <label htmlFor={modeId}>{t('主题')}</label>
      <select id={modeId} value={appearance.mode} onChange={event => onChange({ mode: event.target.value })}>
        <option value="system">{t('跟随系统')}</option>
        <option value="light">{t('浅色')}</option>
        <option value="dark">{t('深色')}</option>
      </select>
      <fieldset className="appearance-swatches">
        <legend>{t('模板色')}</legend>
        <div className="appearance-swatches__options">
          {TEMPLATES.map(([id, label]) => (
            <label key={id} className="appearance-swatch" data-swatch={id}>
              <input type="radio" name={name} checked={appearance.accent === id} onChange={() => onChange({ accent: id })} />
              <span>{t(label)}</span>
              <span className="appearance-swatch__check" aria-hidden="true">✓</span>
            </label>
          ))}
        </div>
      </fieldset>
    </section>
  );
}
