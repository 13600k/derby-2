import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { call, get, useChanges, type Key, type Request } from '../api';
import { EditKey, limitText, loopChoices } from './keys';
import { RequestTable } from './traffic';
import { A, Button, Empty, Page, Problem, Select, useShared } from '../ui';

function Loop({ k }: { k: Key }) {
  const { value, change, error } = useChanges(k, (v) => call('PUT', `/keys/${k.id}`, v));
  return <><Select bare label={`When ${k.name} goes in circles`} value={value!.loop} onChange={(loop) => change({ loop: loop as Key['loop'] })} options={loopChoices} /><Problem>{error}</Problem></>;
}

export function Guards() {
  const { state } = useShared();
  const [editing, setEditing] = useState<Key>();
  const { data } = useQuery({ queryKey: ['requests', 'guards'], queryFn: get<{ requests: Request[] }>('/requests?problems=1&limit=300') });
  const caught = (data?.requests ?? []).filter((r) => r.flags.includes('loop') || r.class === 'limited' || r.class === 'loop');
  const keys = state.keys.filter((k) => !k.revoked);
  return (
    <Page title="Guards" intro="A conversation goes in circles when the same tool call gives the same result 4 times, or the same few calls come round 3 times. You decide what happens for each key.">
      <section>
        <h2>By key</h2>
        {!keys.length ? <Empty title="No keys yet"><p><A to="/keys?add">Create one</A> to set its guards.</p></Empty> : (
          <div className="scroll"><table>
            <thead><tr><th>Key</th><th>When it goes in circles</th><th className="wide">Limits</th><th><span className="hidden">Actions</span></th></tr></thead>
            <tbody>{keys.map((k) => (
              <tr key={k.id}>
                <td className="title">{k.name}</td>
                <td><Loop k={k} /></td>
                <td className="wide">{limitText(k.limits) || <span className="faint">none</span>}</td>
                <td className="r"><Button onClick={() => setEditing(k)}>Edit limits</Button></td>
              </tr>
            ))}</tbody>
          </table></div>
        )}
      </section>
      <section>
        <h2>Caught lately</h2>
        {data && (caught.length ? <RequestTable list={caught.slice(0, 50)} /> : <p className="hint">No loops, and no key has hit a limit.</p>)}
      </section>
      {editing && <EditKey k={editing} onClose={() => setEditing(undefined)} />}
    </Page>
  );
}
