import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';

import { http } from '@/lib/http.ts';

type Signal = 'connected' | 'disconnected' | 'error' | 'unavailable';
type Signals = Partial<Record<'hdmi' | 'usb' | 'sensor', Signal>>;
type Power = { on: boolean | null; signals?: Signals };

export function useHostPower() {
  const [power, setPower] = useState<Power | null>(null);
  const pending = useRef(false);
  const refresh = useCallback(async () => {
    if (pending.current) return;
    pending.current = true;
    try {
      const reply = await http.request({ method: 'get', url: '/api/mesh/host-power', timeout: 3500 });
      setPower(reply.code === 0 ? reply.data : null);
    } catch {
      setPower(null);
    } finally {
      pending.current = false;
    }
  }, []);

  useEffect(() => { void refresh(); }, [refresh]);

  const powered = power?.signals
    ? Object.values(power.signals).includes('connected')
    : power?.on === true;
  return { power, powered, refresh };
}

const inputs = ['hdmi', 'usb', 'sensor'] as const;
const signalColor = {
  connected: 'bg-emerald-400',
  disconnected: 'bg-neutral-500',
  unavailable: 'bg-neutral-500',
  error: 'bg-red-400'
};

export function HostPowerInputs({ signals }: { signals?: Signals }) {
  const { t } = useTranslation();
  const names = { hdmi: 'HDMI', usb: 'USB', sensor: t('power.signals.sensor', 'Sensor') };
  const descriptions = {
    connected: t('power.signals.connected', 'Connected'),
    disconnected: t('power.signals.disconnected', 'Not connected'),
    error: t('power.signals.error', 'Read error'),
    unavailable: t('power.signals.unavailable', 'Unavailable')
  };

  return (
    <dl className="m-0 grid min-w-[134px] gap-1 text-xs" aria-label={t('power.signals.title', 'Host power signals')}>
      {inputs.map((input) => {
        const reported = signals?.[input];
        const state = reported && Object.prototype.hasOwnProperty.call(signalColor, reported) ? reported : 'unavailable';
        return (
          <div key={input} className="flex items-center justify-between gap-3">
            <dt className="flex items-center gap-1.5 font-semibold">
              <span aria-hidden="true" className={`size-1.5 shrink-0 rounded-full ${signalColor[state]}`} />
              {names[input]}
            </dt>
            <dd className="m-0">
              {input === 'sensor' && state === 'disconnected'
                ? t('power.signals.inactive', 'Inactive')
                : descriptions[state]}
            </dd>
          </div>
        );
      })}
    </dl>
  );
}
