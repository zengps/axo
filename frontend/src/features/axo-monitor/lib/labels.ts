import { useTranslation } from 'react-i18next';
import type { ProbeMode } from '../data/monitor';

// Feature-local copy is intentional: this isolated feature does not modify Axon's locales.
export function useMonitorText() {
  const { i18n } = useTranslation();
  const chinese = i18n.language.startsWith('zh');
  return {
    text: (english: string, chineseText: string) => chinese ? chineseText : english,
    locale: chinese ? 'zh-CN' : 'en-US',
  };
}

export function modeLabel(mode: ProbeMode, text: (english: string, chinese: string) => string): string {
  return mode === 'iq' ? text('Answer check', '答题校验') : text('Response check', '响应检测');
}

export function formatTime(timestamp: number, locale: string): string {
  if (!timestamp) return '—';
  return new Date(timestamp).toLocaleString(locale, {
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  });
}

export function formatLatency(milliseconds: number, locale: string): string {
  return `${(milliseconds / 1000).toLocaleString(locale, { maximumFractionDigits: 2 })} ${locale.startsWith('zh') ? '秒' : 's'}`;
}

export function percent(value: number): string {
  return `${(value * 100).toFixed(1)}%`;
}

export function hourLabel(hour: number): string {
  return `${String(hour).padStart(2, '0')}:00`;
}

export function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
