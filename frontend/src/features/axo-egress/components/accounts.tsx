import { useEffect, useId, useMemo, useState, type FormEvent } from 'react';
import { Globe2, Pencil, Plus } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Textarea } from '@/components/ui/textarea';
import {
  accountDisplayGroup,
  useDeleteAccount,
  useSaveAccount,
  useSaveAccountGroup,
  type AccountInput,
  type EgressChannel,
  type EgressTransport,
  type SiteAccount,
  type TransportProfile,
} from '../data/egress';
import { AccountRow, type AccountBinding } from './account-row';
import { egressControlsClassName, ErrorNotice } from './shared';
import { displayOrderKey, orderAccounts, orderGroups, parseDisplayOrder, replaceAccountOrder, type DisplayOrder } from '../data/display-order';
import { SortableDisplayList } from './sortable-display-list';

type GroupEdit = { kind: 'rename'; name: string; accounts: SiteAccount[] } | { kind: 'move'; account: SiteAccount };

export function Accounts({
  accounts,
  channels,
  profiles,
  transports,
  onConfigure,
}: {
  accounts: SiteAccount[];
  channels: EgressChannel[];
  profiles: TransportProfile[];
  transports?: EgressTransport[];
  onConfigure: (channel: EgressChannel) => void;
}) {
  const { t } = useTranslation();
  const [editing, setEditing] = useState<SiteAccount | 'new' | null>(null);
  const [deleting, setDeleting] = useState<SiteAccount | null>(null);
  const [groupEditing, setGroupEditing] = useState<GroupEdit | null>(null);
  const [order, setOrder] = useState<DisplayOrder>(() => {
    try { return parseDisplayOrder(localStorage.getItem(displayOrderKey)); }
    catch { return { groups: [], accounts: [] }; }
  });
  const [orderSaveFailed, setOrderSaveFailed] = useState(false);
  useEffect(() => {
    try {
      localStorage.setItem(displayOrderKey, JSON.stringify(order));
      setOrderSaveFailed(false);
    } catch { setOrderSaveFailed(true); }
  }, [order]);
  const remove = useDeleteAccount();
  const byAccount = useMemo(() => {
    const map = new Map<number, AccountBinding[]>();
    for (const channel of channels)
      for (const key of channel.credentials) {
        const bindings = map.get(key.account_id) ?? [];
        bindings.push({ channel, key });
        map.set(key.account_id, bindings);
      }
    return map;
  }, [channels]);
  const groups = useMemo(() => {
    const grouped = new Map<string, SiteAccount[]>();
    for (const account of accounts) {
      const group = accountDisplayGroup(account) || t('axoEgress.account.siteUnknown');
      const members = grouped.get(group) ?? [];
      members.push(account);
      grouped.set(group, members);
    }
    return orderGroups([...grouped.entries()].map(([name, members]): [string, SiteAccount[]] => [name, orderAccounts(members, order.accounts)]), order.groups);
  }, [accounts, order, t]);
  const groupNames = groups.map(([name]) => name).filter(Boolean);

  return (
    <section className={`space-y-4 ${egressControlsClassName}`} aria-labelledby='site-accounts-title'>
      <div className='flex flex-wrap items-center justify-between gap-3'>
        <h2 id='site-accounts-title' className='text-2xl font-semibold'>
          {t('axoEgress.account.title')}
        </h2>
        <div className='flex flex-wrap items-center gap-2'>
          <Button variant='ghost' size='sm' onClick={() => setOrder({ groups: [], accounts: [] })}>
            {t('axoEgress.order.reset')}
          </Button>
          <Button variant='outline' size='sm' onClick={() => setEditing('new')}>
            <Plus />
            {t('axoEgress.account.create')}
          </Button>
        </div>
      </div>
      {orderSaveFailed && <p role='alert' className='text-destructive text-sm'>{t('axoEgress.order.saveFailed')}</p>}
      {accounts.length === 0 ? (
        <p className='text-muted-foreground rounded-xl border border-dashed p-6 text-base'>{t('axoEgress.account.empty')}</p>
      ) : (
        <SortableDisplayList items={groups} itemId={([name]) => name} itemName={([name]) => name}
          onReorder={(items) => setOrder((current) => ({ ...current, groups: items.map(([name]) => name) }))} className='space-y-4'>
          {([name, members], groupDragArea) => (
            <section className='min-w-0 space-y-1.5' data-account-group={name}>
              <div {...groupDragArea} className='hover:bg-muted/40 focus-visible:ring-ring flex min-h-11 min-w-0 cursor-default flex-wrap items-center gap-3 rounded-lg px-3 py-2 text-lg focus-visible:ring-2 focus-visible:outline-none'>
                <Globe2 className='text-muted-foreground size-4 shrink-0' aria-hidden='true' />
                <h3 className='min-w-0 break-words font-semibold'>{name || t('axoEgress.account.siteUnknown')}</h3>
                <Button
                  type='button'
                  size='sm'
                  variant='ghost'
                  onClick={() => setGroupEditing({ kind: 'rename', name, accounts: members })}
                  aria-label={`${t('axoEgress.group.rename')} · ${name || t('axoEgress.account.siteUnknown')}`}
                >
                  <Pencil className='size-3.5' />
                  {t('axoEgress.group.rename')}
                </Button>
              </div>
              <SortableDisplayList items={members} itemId={(account) => account.id} itemName={(account) => account.name}
                onReorder={(items) => setOrder((current) => ({ ...current, accounts: replaceAccountOrder(current.accounts, items.map((account) => account.id)) }))} className='space-y-1.5'>
                {(account, accountDragArea) => (
                  <div className='min-w-0' data-account-id={account.id}>
                    <AccountRow
                      account={account}
                      dragArea={accountDragArea}
                      bindings={byAccount.get(account.id) ?? []}
                      profiles={profiles}
                      transports={transports}
                      onConfigure={onConfigure}
                      onEdit={() => setEditing(account)}
                      onMove={() => setGroupEditing({ kind: 'move', account })}
                      onDelete={() => {
                        remove.reset();
                        setDeleting(account);
                      }}
                    />
                  </div>
                )}
              </SortableDisplayList>
            </section>
          )}
        </SortableDisplayList>
      )}
      {editing !== null && (
        <AccountEditor
          key={editing === 'new' ? 'new' : editing.id}
          account={editing === 'new' ? undefined : editing}
          onClose={() => setEditing(null)}
          groupNames={groupNames}
          boundChannels={editing === 'new' ? [] : [...new Map((byAccount.get(editing.id) ?? []).map(({ channel }) => [channel.id, channel])).values()]}
        />
      )}
      {groupEditing !== null && (
        <GroupEditor target={groupEditing} groupNames={groupNames} onClose={() => setGroupEditing(null)} />
      )}
      <Dialog
        open={deleting !== null}
        onOpenChange={(open) => {
          if (!open && !remove.isPending) setDeleting(null);
        }}
      >
        <DialogContent className={`max-h-[90vh] overflow-y-auto ${egressControlsClassName}`}>
          <DialogHeader>
            <DialogTitle>{t('axoEgress.account.deleteTitle')}</DialogTitle>
            <DialogDescription>
              {deleting?.name} · {t('axoEgress.account.deleteHint')}
            </DialogDescription>
          </DialogHeader>
          {remove.error && <ErrorNotice error={remove.error} />}
          <Button
            variant='destructive'
            disabled={remove.isPending}
            onClick={() => {
              if (deleting) remove.mutate(deleting.id, { onSuccess: () => setDeleting(null) });
            }}
          >
            {t('axoEgress.account.delete')}
          </Button>
        </DialogContent>
      </Dialog>
    </section>
  );
}

function AccountEditor({ account, boundChannels, groupNames, onClose }: { account?: SiteAccount; boundChannels: EgressChannel[]; groupNames: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const save = useSaveAccount();
  const [input, setInput] = useState<AccountInput>({
    name: account?.name ?? '',
    site: account?.site ?? '',
    display_group: account?.display_group ?? '',
    proxy_url: account?.proxy_url ?? '',
    remark: account?.remark ?? '',
  });
  const [validation, setValidation] = useState('');
  const update = (key: keyof AccountInput, value: string) => setInput((current) => ({ ...current, [key]: value }));
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!input.name.trim()) {
      setValidation(t('axoEgress.account.validation.name'));
      return;
    }
    setValidation('');
    save.mutate(
      { id: account?.id, input: { ...input, name: input.name.trim(), site: input.site.trim(), proxy_url: input.proxy_url.trim() } },
      { onSuccess: onClose }
    );
  };
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !save.isPending) onClose();
      }}
    >
      <DialogContent className={`max-h-[90vh] overflow-y-auto ${egressControlsClassName}`}>
        <DialogHeader>
          <DialogTitle>{t(account ? 'axoEgress.account.edit' : 'axoEgress.account.create')}</DialogTitle>
          <DialogDescription>{t('axoEgress.account.notLoginUser')}</DialogDescription>
        </DialogHeader>
        {account && <section className='min-w-0 space-y-2 rounded-lg border p-3'>
          <p className='text-sm'>{t('axoEgress.account.sharedScope', { count: boundChannels.length })}</p>
          {boundChannels.length > 0 && <ul className='list-disc pl-5 text-sm [overflow-wrap:anywhere]'>
            {boundChannels.map((channel) => <li key={channel.id}>{channel.name} · #{channel.id}</li>)}
          </ul>}
        </section>}
        <form onSubmit={submit} className='space-y-4'>
          <fieldset className='space-y-4' disabled={save.isPending}>
            <div className='space-y-2'>
              <Label htmlFor='account-name'>{t('axoEgress.account.name')}</Label>
              <Input
                id='account-name'
                value={input.name}
                onChange={(event) => update('name', event.target.value)}
                required
                autoComplete='off'
              />
            </div>
            <div className='space-y-2'>
              <Label htmlFor='account-site'>{t('axoEgress.account.site')}</Label>
              <Input id='account-site' value={input.site} onChange={(event) => update('site', event.target.value)} autoComplete='off' />
            </div>
            <GroupField value={input.display_group ?? ''} names={groupNames} onChange={(value) => update('display_group', value)} />
            <div className='space-y-2'>
              <Label htmlFor='account-proxy'>{t('axoEgress.account.proxy')}</Label>
              <Input
                id='account-proxy'
                value={input.proxy_url}
                onChange={(event) => update('proxy_url', event.target.value)}
                autoComplete='off'
                spellCheck={false}
                aria-describedby='account-proxy-hint'
              />
              <p id='account-proxy-hint' className='text-base'>
                {t('axoEgress.account.proxyHint')}
              </p>
            </div>
            <div className='space-y-2'>
              <Label htmlFor='account-remark'>{t('axoEgress.account.remark')}</Label>
              <Textarea id='account-remark' value={input.remark} onChange={(event) => update('remark', event.target.value)} />
            </div>
          </fieldset>
          {validation && (
            <p role='alert' className='text-destructive text-base'>
              {validation}
            </p>
          )}
          {save.error && <ErrorNotice error={save.error} />}
          <Button type='submit' disabled={save.isPending}>
            {t(save.isPending ? 'axoEgress.channel.saving' : 'axoEgress.channel.save')}
          </Button>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function GroupField({ value, names, onChange, required = false }: {
  value: string;
  names: string[];
  onChange: (value: string) => void;
  required?: boolean;
}) {
  const { t } = useTranslation();
  const id = useId();
  return (
    <div className='min-w-0 space-y-2'>
      <Label htmlFor={id}>{t('axoEgress.group.label')}</Label>
      <Input
        id={id}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        list={`${id}-options`}
        autoComplete='off'
        required={required}
        placeholder={t('axoEgress.group.placeholder')}
        aria-describedby={`${id}-hint`}
      />
      <datalist id={`${id}-options`}>
        {names.map((name) => <option key={name} value={name} />)}
      </datalist>
      <p id={`${id}-hint`} className='text-muted-foreground text-sm'>{t(required ? 'axoEgress.group.renameHint' : 'axoEgress.group.inputHint')}</p>
    </div>
  );
}

function GroupEditor({ target, groupNames, onClose }: { target: GroupEdit; groupNames: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const save = useSaveAccountGroup();
  const rename = target.kind === 'rename';
  const [name, setName] = useState(rename ? target.name : target.account.display_group ?? '');
  const [validation, setValidation] = useState('');
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const display_group = name.trim();
    if (rename && !display_group) {
      setValidation(t('axoEgress.group.nameRequired'));
      return;
    }
    setValidation('');
    save.mutate(
      target.kind === 'rename'
        ? { account_ids: target.accounts.map((account) => account.id), display_group }
        : { id: target.account.id, display_group },
      { onSuccess: onClose }
    );
  };
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) onClose(); }}>
      <DialogContent className={`max-h-[90vh] overflow-y-auto ${egressControlsClassName}`}>
        <DialogHeader>
          <DialogTitle>{t(rename ? 'axoEgress.group.rename' : 'axoEgress.group.move')}</DialogTitle>
          <DialogDescription>{t('axoEgress.group.safeHint')}</DialogDescription>
        </DialogHeader>
        <p className='text-sm break-words'>
          {target.kind === 'rename'
            ? `${target.name || t('axoEgress.account.siteUnknown')} · ${t('axoEgress.group.members', { count: target.accounts.length })}`
            : `${target.account.name} · ${t('axoEgress.account.site')}: ${target.account.site || '—'}`}
        </p>
        <form onSubmit={submit} className='space-y-4'>
          <fieldset disabled={save.isPending}>
            <GroupField value={name} names={groupNames} onChange={setName} required={rename} />
          </fieldset>
          {validation && <p role='alert' className='text-destructive text-sm'>{validation}</p>}
          {save.error && <ErrorNotice error={save.error} />}
          <Button type='submit' disabled={save.isPending}>
            {t(save.isPending ? 'axoEgress.channel.saving' : 'axoEgress.channel.save')}
          </Button>
        </form>
      </DialogContent>
    </Dialog>
  );
}
