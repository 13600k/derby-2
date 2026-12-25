import '@fontsource-variable/archivo/standard.css';
import './styles.css';
import { QueryClientProvider, useQueryClient } from '@tanstack/react-query';
import { StrictMode, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { call, client, useRouter, useSession, type State } from './api';
import { A, Button, Icon, Problem, StateProvider, usePath } from './ui';
import { Silks } from './silks';
import { SignIn } from './pages/signin';
import { Overview } from './pages/overview';
import { ModelPage, Models } from './pages/models';
import { Decide } from './pages/decide';
import { EndpointPage, Endpoints } from './pages/endpoints';
import { TrafficPage } from './pages/traffic';
import { Guards } from './pages/guards';
import { Keys } from './pages/keys';
import { SettingsPage, applyTheme, theme } from './pages/settings';

const nav: [string, string][] = [['/', 'Overview'], ['/models', 'Models'], ['/endpoints', 'Endpoints'], ['/traffic', 'Traffic'], ['/guards', 'Guards'], ['/keys', 'API keys'], ['/settings', 'Settings']];

/** Keeps the page current: member conditions every few seconds, requests as they finish. */
function useLive() {
  const qc = useQueryClient();
  useEffect(() => {
    const es = new EventSource('/api/live');
    let timer = 0;
    es.addEventListener('tick', (e) => {
      const status = JSON.parse(e.data);
      qc.setQueryData<State>(['state'], (s) => s && { ...s, status });
    });
    const reload = () => {
      timer ||= window.setTimeout(() => {
        timer = 0;
        for (const k of ['requests', 'summary', 'state']) void qc.invalidateQueries({ queryKey: [k] });
      }, 1000); // the log is written twice a second
    };
    es.addEventListener('request', reload);
    es.addEventListener('open', reload); // for what finished just before, or while the connection was lost
    return () => { es.close(); clearTimeout(timer); };
  }, [qc]);
}

function Route() {
  const { path, query } = usePath();
  const [, page = '', ...rest] = path.split('/');
  const id = decodeURIComponent(rest.join('/')), add = query.has('add');
  switch (page) {
    case '': return <Overview />;
    case 'models': return id && query.has('decide') ? <Decide key={id} id={id} /> : id ? <ModelPage key={id} id={id} /> : <Models key={String(add)} add={add} />;
    case 'endpoints': return id ? <EndpointPage key={id} id={id} /> : <Endpoints key={String(add)} add={add} />;
    case 'traffic': return <TrafficPage query={query} />;
    case 'guards': return <Guards />;
    case 'keys': return <Keys key={String(add)} add={add} />;
    case 'settings': return <SettingsPage />;
    default: return <div className="top"><h1>There is no page here</h1></div>;
  }
}

function Shell({ version }: { version: string }) {
  const { data, error } = useRouter();
  const qc = useQueryClient();
  const { path } = usePath();
  const [menu, setMenu] = useState(false);
  useLive();
  const here = (to: string) => (to === '/' ? path === '/' : path === to || path.startsWith(to + '/'));
  useEffect(() => { document.title = `${nav.find(([to]) => here(to))?.[1] ?? 'derby-2'} | derby-2`; });
  return (
    <div className="shell">
      <a className="skip" href="#main">Skip to the page</a>
      <header className="rail">
        <A to="/" className="brand"><Silks silk={{ a: '#ffffff', b: '#f3c33c', pattern: 'band' }} size={28} />derby-2</A>
        <button type="button" className="menu" aria-expanded={menu} aria-controls="nav" onClick={() => setMenu(!menu)}><Icon name={menu ? 'close' : 'menu'} />Menu</button>
        <nav id="nav" className={menu ? 'open' : ''} aria-label="Main">
          <ul>{nav.map(([to, label]) => <li key={to}><A to={to} aria-current={here(to) ? 'page' : undefined} onClick={() => setMenu(false)}>{label}</A></li>)}</ul>
          <div className="foot"><button type="button" onClick={async () => { await call('POST', '/logout').catch(() => {}); qc.clear(); location.assign('/'); }}>Sign out</button><span>Version {version}</span></div>
        </nav>
      </header>
      <main id="main" tabIndex={-1}>
        {error && <Problem>{error.message}</Problem>}
        {data && <StateProvider state={data}><Route /></StateProvider>}
      </main>
    </div>
  );
}

function App() {
  const { data, error, refetch } = useSession();
  if (error) return <main className="gate"><form><h1>The router doesn’t answer</h1><Problem>{error.message}</Problem><Button kind="main" onClick={() => refetch()}>Try again</Button></form></main>;
  if (!data) return null;
  return data.signed_in ? <Shell version={data.version} /> : <SignIn setup={data.needs_setup} />;
}

applyTheme(theme());
createRoot(document.getElementById('root')!).render(<StrictMode><QueryClientProvider client={client}><App /></QueryClientProvider></StrictMode>);
