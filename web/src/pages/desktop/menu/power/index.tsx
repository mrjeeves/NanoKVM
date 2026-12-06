import { useEffect, useRef, useState } from 'react';
import { Divider, Switch, Tooltip } from 'antd';
import clsx from 'clsx';
import { LoaderCircleIcon, PowerIcon } from 'lucide-react';
import { useTranslation } from 'react-i18next';

import * as localstorage from '@/lib/localstorage.ts';
import { MenuItem } from '@/components/menu-item.tsx';
import { HostPowerInputs, useHostPower } from '@/components/host-power-inputs.tsx';

import { PowerLong } from './power-long.tsx';
import { PowerShort } from './power-short.tsx';
import { Reset } from './reset.tsx';

export const Power = () => {
  const { t } = useTranslation();

  const { power, powered, refresh } = useHostPower();
  const [isLoading, setIsLoading] = useState(false);
  const [showConfirm, setShowConfirm] = useState(localstorage.getPowerConfirm);
  const wasLoading = useRef(false);

  useEffect(() => {
    const completed = wasLoading.current && !isLoading;
    wasLoading.current = isLoading;
    if (!completed) return;
    const timer = window.setTimeout(() => void refresh(), 2000);
    return () => window.clearTimeout(timer);
  }, [isLoading, refresh]);

  function updateShowConfirm(value: boolean) {
    setShowConfirm(value);
    localstorage.setPowerConfirm(value);
  }

  const icon = (
    <div
      className={clsx(
        'h-[18px] w-[18px]',
        powered ? 'text-green-600' : 'text-neutral-300 hover:text-white'
      )}
    >
      {isLoading ? (
        <LoaderCircleIcon className="animate-spin" size={18} />
      ) : (
        <PowerIcon size={18} />
      )}
    </div>
  );

  const content = (
    <div className="min-w-[200px]">
      <div className="flex items-center justify-between px-1">
        <span className="text-base font-bold text-neutral-300">{t('power.title')}</span>

        <div className="flex items-center space-x-2">
          <Tooltip title={t('power.showConfirmTip')} placement="right">
            <div className="flex items-center space-x-2">
              <span className="text-xs text-neutral-400">{t('power.showConfirm')}</span>

              <Switch size="small" checked={showConfirm} onChange={updateShowConfirm} />
            </div>
          </Tooltip>
        </div>
      </div>

      <Divider style={{ margin: '10px 0 15px 0' }} />

      <div className="flex flex-col space-y-1">
        <Reset showConfirm={showConfirm} isLoading={isLoading} setIsLoading={setIsLoading} />
        <PowerShort showConfirm={showConfirm} isLoading={isLoading} setIsLoading={setIsLoading} />
        <PowerLong showConfirm={showConfirm} isLoading={isLoading} setIsLoading={setIsLoading} />
      </div>
    </div>
  );

  return (
    <MenuItem
      title={t('power.title')}
      tooltip={<HostPowerInputs signals={power?.signals} />}
      onTooltipOpen={() => void refresh()}
      icon={icon}
      content={content}
    />
  );
};
