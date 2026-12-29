'use client';

import { memo } from 'react';
import type { Row } from '@tanstack/react-table';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Switch } from '@/components/ui/switch';
import { useUpdateChannelStatus } from '../data/channels';
import type { Channel } from '../data/schema';

export const StatusSwitchCell = memo(({ row: { original: channel } }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const { canWrite, isPending, updateStatus } = useUpdateChannelStatus(channel.id);
  const isEnabled = channel.status === 'enabled';
  const disabled = channel.status === 'archived' || isPending;

  if (!canWrite) return <Badge variant='outline'>{channel.status}</Badge>;

  return (
    <div className='flex justify-center'>
      <Switch
        checked={isEnabled}
        disabled={disabled}
        aria-label={`${t('common.columns.status')}: ${channel.name}`}
        data-testid='channel-status-switch'
        onCheckedChange={(checked) => {
          if (disabled || checked === isEnabled) return;
          updateStatus(checked ? 'enabled' : 'disabled');
        }}
      />
    </div>
  );
});

StatusSwitchCell.displayName = 'StatusSwitchCell';
