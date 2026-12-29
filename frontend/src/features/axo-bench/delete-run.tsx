import { Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { Button } from '@/components/ui/button';
import { cn } from '@/lib/utils';
import { useDeleteRun, type Run, type Scope } from './data';

export function DeleteRunButton({ run, onDelete, iconOnly = false, className }: {
  run: Run; onDelete: (run: Run) => void; iconOnly?: boolean; className?: string;
}) {
  const { t, i18n } = useTranslation();
  if (run.status === 'running') return null;
  const label = t('bench.deleteLabel', {
    channel: run.channel.trim(), model: run.model, time: new Date(run.created_at).toLocaleString(i18n.language),
  });
  return (
    <Button type='button' size={iconOnly ? 'icon-sm' : 'sm'} variant='ghost' aria-label={label} title={label} data-testid={`bench-delete-${run.id}`}
      className={cn('hover:text-destructive hover:bg-destructive/10', iconOnly ? 'text-muted-foreground' : 'text-destructive', className)}
      onClick={() => onDelete(run)}>
      <Trash2 aria-hidden />{!iconOnly && t('common.actions.delete')}
    </Button>
  );
}

export function DeleteRunDialog({ scope, run, onCancel, onDeleted }: {
  scope: Scope; run: Run; onCancel: () => void; onDeleted: (id: string) => void;
}) {
  const { t, i18n } = useTranslation();
  const remove = useDeleteRun(scope);
  return (
    <ConfirmDialog open destructive isLoading={remove.isPending} title={t(scope.keepalive ? 'bench.reading.deleteTitle' : 'bench.deleteTitle')}
      onOpenChange={(open) => { if (!open && !remove.isPending) onCancel(); }}
      cancelBtnText={t('common.actions.cancel')} confirmText={t('common.actions.delete')}
      desc={
        <div className='space-y-2 [overflow-wrap:anywhere]'>
          <p className='text-foreground font-medium'>{run.channel.trim()} · {run.model} · {new Date(run.created_at).toLocaleString(i18n.language)}</p>
          <p>{t(scope.keepalive ? 'bench.reading.deleteNote' : 'bench.deleteNote')}</p>
          {run.artifact && <p className='text-destructive font-medium'>{t('bench.deleteWork')}</p>}
          {remove.error && <p role='alert' className='text-destructive'>{remove.error.message}</p>}
        </div>
      }
      handleConfirm={() => remove.mutate(run.id, { onSuccess: () => { onDeleted(run.id); toast.success(t('bench.deleted')); } })}
    />
  );
}
