import { useMemo, useRef } from 'react';
import { Maximize2, RefreshCw } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { useArtifact, type Scope } from './data';

// The outer frame owns the navigation policy. A sandboxed child can otherwise
// navigate its own browsing context even when connect-src and top navigation are blocked.
const policy = `default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; connect-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'`;
const privateDocument = `<meta name="referrer" content="no-referrer"><meta http-equiv="x-dns-prefetch-control" content="off">`;

function previewDocument(html: string) {
  const inner = `<!doctype html><meta http-equiv="Content-Security-Policy" content="${policy}; frame-src 'none'">${privateDocument}
    <script>addEventListener('click',e=>{if(e.target.closest?.('a[href],area[href]'))e.preventDefault()},true)</script>${html}`;
  return `<!doctype html><meta http-equiv="Content-Security-Policy" content="${policy}; frame-src about:">${privateDocument}
    <style>html,body{margin:0;height:100%;overflow:hidden}iframe{display:block;border:0;width:100%;height:100%}</style>
    <iframe sandbox="allow-scripts" referrerpolicy="no-referrer" srcdoc="${inner.replaceAll('&', '&amp;').replaceAll('"', '&quot;')}"></iframe>`;
}

export function Artifact({ scope, id }: { scope: Scope; id: string }) {
  const { t } = useTranslation();
  const preview = useRef<HTMLDivElement>(null);
  const artifact = useArtifact(scope, id);
  const srcDoc = useMemo(() => artifact.data === undefined ? undefined : previewDocument(artifact.data), [artifact.data]);
  if (artifact.error) return (
    <div role='alert' className='text-destructive flex flex-wrap items-center gap-2 p-4 text-sm'>
      {artifact.error.message}
      <Button variant='outline' size='sm' onClick={() => void artifact.refetch()}><RefreshCw />{t('common.refresh')}</Button>
    </div>
  );
  if (!srcDoc) return <p role='status' className='text-muted-foreground p-4 text-sm'>{t('common.loading')}</p>;

  return (
    <div ref={preview} className='relative h-full min-h-0 w-full flex-1 bg-white'>
      <Button size='sm' variant='outline'
        className='bg-background/85 hover:bg-background absolute top-2 right-2 z-10 h-7 gap-1.5 px-2.5 text-xs shadow-sm backdrop-blur-sm [div:fullscreen_&]:hidden'
        onClick={() => {
          const panel = preview.current;
          if (!panel?.requestFullscreen) return toast.error(t('bench.fullscreenError'));
          void panel.requestFullscreen().catch(() => toast.error(t('bench.fullscreenError')));
        }}>
        <Maximize2 className='size-3.5' />{t('bench.fullscreen')}
      </Button>
      <iframe title={t('bench.artifact')} sandbox='allow-scripts' referrerPolicy='no-referrer' srcDoc={srcDoc}
        className='block h-full w-full border-0 bg-white' />
    </div>
  );
}
