import { useLayoutEffect, useRef, useState } from 'react';
import { ArrowRight, Check, Copy, Plus, Users } from 'lucide-react';
import { toast } from 'sonner';
import { useTranslation } from 'react-i18next';
import { copyTextToClipboard } from '@/lib/clipboard';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { canIssueKey, RecipientError, type IssuedKey, type RecipientChange, type RecipientDirectory } from '../data/managed-recipients';
import { useManagedRecipientScope, useManagedRecipients, type RecipientScope } from '../hooks/use-managed-recipients';
import { MetadataStatus, RecipientEditor, type RecipientAction } from './managed-recipient-editor';

export function ManagedRecipientsEntry() {
  const scope = useManagedRecipientScope();
  // Unmount the entire dialog (including a receipt or an unsaved edit), not just its list.
  return scope && <RecipientLauncher key={JSON.stringify([scope.ownerId, scope.projectId, scope.session])} scope={scope} />;
}

function RecipientLauncher({ scope }: { scope: RecipientScope }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button type='button' data-testid='managed-recipients-open' variant='outline' className='w-fit max-w-full shrink-0'>
          <Users />{t('apikeys.managed.title')}<ArrowRight />
        </Button>
      </DialogTrigger>
      {open && (
        <DialogContent className='sm:max-w-2xl'>
          <DialogHeader>
            <DialogTitle>{t('apikeys.managed.title')}</DialogTitle>
            <DialogDescription>{t('apikeys.managed.description')}</DialogDescription>
          </DialogHeader>
          <ManagedRecipientPanel scope={scope} onClose={() => setOpen(false)} />
        </DialogContent>
      )}
    </Dialog>
  );
}

export function RecipientList({ data, busy, onAction }: { data: RecipientDirectory; busy: boolean; onAction: (action: RecipientAction) => void }) {
  const { t } = useTranslation();
  const byId = new Map(data.channels.map((channel) => [channel.id, channel]));
  return (
    <div className='space-y-3'>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h3 className='font-semibold'>{t('apikeys.managed.people', { count: data.recipients.length })}</h3>
        <Button size='sm' data-testid='managed-recipient-add' disabled={busy} onClick={() => onAction({ kind: 'create' })}>
          <Plus />{t('apikeys.managed.add')}
        </Button>
      </div>
      {!data.recipients.length && <p className='text-muted-foreground rounded-lg border border-dashed p-4 text-sm'>{t('apikeys.managed.empty')}</p>}
      {data.recipients.map((target) => (
        <section key={target.id} data-recipient-id={target.id} aria-label={`${target.name} · ${target.id}`} className='space-y-3 rounded-lg border p-4'>
          <div className='flex items-center justify-between gap-3'>
            <div className='min-w-0'>
              <h4 className='break-words font-semibold'>{target.name}</h4>
              <code className='text-muted-foreground break-all text-xs'>{target.id}</code>
            </div>
            <MetadataStatus status={target.enabled ? 'enabled' : 'disabled'} />
          </div>
          {!target.enabled && <p className='text-sm'>{t('apikeys.managed.disabled')}</p>}
          <div className='flex flex-wrap items-center gap-1.5 text-sm'>
            <span className='font-medium'>{t('apikeys.managed.channels')}</span>
            {!target.channel_ids.length && <Badge variant='secondary'>{t('apikeys.managed.zero')}</Badge>}
            {target.channel_ids.map((id) => (
              <Badge key={id} variant='outline' className='max-w-full whitespace-normal break-all'>
                {byId.get(id)?.name ?? t('apikeys.managed.missingChannel')} #{id}
              </Badge>
            ))}
          </div>
          <details className='text-sm'>
            <summary className='cursor-pointer'>{t('apikeys.managed.keys', { count: target.keys.length })}</summary>
            <ul className='mt-1 space-y-1 ps-4'>
              {target.keys.map((key) => <li key={key.id} className='flex flex-wrap items-center gap-2'>
                <span className='break-all'>{key.name} <code className='text-muted-foreground text-xs'>#{key.id}</code></span>
                <MetadataStatus status={key.status} />
              </li>)}
            </ul>
          </details>
          <div className='flex flex-wrap gap-2'>
            <Button size='sm' variant='outline' data-testid='managed-recipient-edit' disabled={busy} onClick={() => onAction({ kind: 'update', target })}>
              {t('apikeys.managed.edit')}
            </Button>
            <Button size='sm' data-testid='managed-recipient-issue' disabled={busy || !canIssueKey(target, data.channels)}
              onClick={() => onAction({ kind: 'issue', target })}>{t('apikeys.managed.issue')}</Button>
          </div>
        </section>
      ))}
    </div>
  );
}

function OneTimeKey({ receipt, recipient, onDismiss }: { receipt: IssuedKey; recipient: { id: string; name: string }; onDismiss: () => void }) {
  const { t } = useTranslation();
  const [isCopied, setCopied] = useState(false);
  const handleCopy = async () => {
    try {
      await copyTextToClipboard(receipt.key);
      setCopied(true);
      toast.success(t('apikeys.messages.copied'));
    } catch {
      toast.error(t('common.errors.copyFailed'));
    }
  };
  return (
    <section data-testid='managed-key-receipt' className='space-y-3 rounded-lg border p-4'>
      <h3 className='font-semibold'>{t('apikeys.managed.issued', { recipient: recipient.name, name: receipt.name, id: receipt.id })}</h3>
      <code className='text-muted-foreground break-all text-xs'>{recipient.id}</code>
      <p className='text-muted-foreground text-sm'>{t('apikeys.managed.once')}</p>
      <code tabIndex={0} data-testid='managed-recipient-secret' className='bg-muted block select-all break-all rounded-md p-3 text-sm'>{receipt.key}</code>
      <div className='flex flex-wrap justify-end gap-2'>
        <Button variant='outline' onClick={handleCopy}>{isCopied ? <Check /> : <Copy />}{t('apikeys.actions.copy')}</Button>
        <Button data-testid='managed-key-dismiss' onClick={onDismiss}>{t('apikeys.managed.dismiss')}</Button>
      </div>
    </section>
  );
}

type Screen = RecipientAction | { kind: 'list' } | { kind: 'receipt'; receipt: IssuedKey; recipient: { id: string; name: string } };

export function ManagedRecipientPanel({ scope, onClose }: { scope: RecipientScope; onClose: () => void }) {
  const { t } = useTranslation();
  const { query, submit, projectName } = useManagedRecipients(scope);
  const [screen, setScreen] = useState<Screen>({ kind: 'list' });
  const [notice, setNotice] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const sending = useRef(false);
  const mounted = useRef(false);
  useLayoutEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  const save = async (change: RecipientChange) => {
    if (!mounted.current || sending.current || screen.kind !== change.kind) return;
    sending.current = true;
    setSaving(true);
    setNotice(null);
    try {
      const receipt = await submit(change);
      if (!mounted.current) return;
      if (receipt && screen.kind === 'issue') {
        setScreen({ kind: 'receipt', receipt, recipient: { name: screen.target.name, id: screen.target.id } });
      } else {
        setScreen({ kind: 'list' });
        setNotice(change.kind === 'create' ? 'created' : 'saved');
      }
    } catch (error) {
      if (!mounted.current) return;
      setScreen({ kind: 'list' }); // discard the draft/revision; another write requires a fresh, explicit choice
      setNotice(error instanceof RecipientError ? error.problem : 'unconfirmed');
    } finally {
      sending.current = false;
      if (mounted.current) setSaving(false);
    }
  };
  const denied = query.error instanceof RecipientError && ['denied', 'scope'].includes(query.error.problem);
  useLayoutEffect(() => {
    if (denied) setScreen({ kind: 'list' });
  }, [denied]);
  return (
    <div className='min-w-0 space-y-4'>
      <div className='bg-muted space-y-1 rounded-lg p-3 text-sm'>
        <p>{t('apikeys.managed.project')} {projectName && <strong>{projectName} </strong>}<code className='break-all text-xs'>{scope.projectId}</code></p>
        <p>{t('apikeys.managed.routing')}</p>
      </div>
      {notice && <p role={notice === 'created' || notice === 'saved' ? 'status' : 'alert'} className='rounded-md border p-3 text-sm'>{t(`apikeys.managed.notice.${notice}`)}</p>}
      {screen.kind === 'receipt' && !denied ? (
        <OneTimeKey receipt={screen.receipt} recipient={screen.recipient} onDismiss={onClose} />
      ) : query.isError ? (
        <div role='alert' className='space-y-2 text-sm'>
          <p>{t(denied ? 'apikeys.managed.readDenied' : 'apikeys.managed.readFailed')}</p>
          <Button size='sm' variant='outline' disabled={query.isFetching} onClick={() => { setScreen({ kind: 'list' }); void query.refetch(); }}>
            {t('common.buttons.retry')}
          </Button>
        </div>
      ) : !query.data || !query.isFetchedAfterMount || (screen.kind === 'list' && query.isFetching) ? (
        <p role='status'>{t('common.loading')}</p>
      ) : screen.kind === 'list' ? (
        <RecipientList data={query.data} busy={saving || query.isFetching} onAction={(action) => { setNotice(null); setScreen(action); }} />
      ) : screen.kind !== 'receipt' && (
        <RecipientEditor key={screen.kind === 'create' ? 'create' : `${screen.kind}:${screen.target.id}`} action={screen}
          channels={query.data.channels} busy={saving || query.isFetching} onCancel={() => setScreen({ kind: 'list' })} onSubmit={save} />
      )}
    </div>
  );
}
