import { useQueryClient } from '@tanstack/react-query';
import { useState, type FormEvent } from 'react';
import { call, useAction } from '../api';
import { Silks } from '../silks';
import { Button, Input, Problem } from '../ui';

const field = [
  { a: '#f3c33c', b: '#1f5fcf', pattern: 'hoops' }, { a: '#d5293c', b: '#ffffff', pattern: 'chevron' }, { a: '#6fc2ec', b: '#d5293c', pattern: 'spots' },
  { a: '#ee7a22', b: '#22262b', pattern: 'halves' }, { a: '#ffffff', b: '#12875d', pattern: 'diamond' },
] as const;

export function SignIn({ setup }: { setup: boolean }) {
  const qc = useQueryClient();
  const { busy, error, setError, run } = useAction();
  const [code, setCode] = useState(''), [password, setPassword] = useState(''), [again, setAgain] = useState('');
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (setup && password !== again) return setError('The two passwords are different.');
    if (await run(() => (setup ? call('POST', '/setup', { code, password }) : call('POST', '/login', { password })))) await qc.invalidateQueries();
  };
  return (
    <main className="gate">
      <div className="lineup" aria-hidden="true">{field.map((s, i) => <Silks key={i} silk={s} size={44} />)}</div>
      <form onSubmit={submit}>
        <h1>{setup ? 'Set up derby-2' : 'Sign in to derby-2'}</h1>
        {setup && <p>The setup code is in the log of the container. This shows it:</p>}
        {setup && <pre className="line">docker logs derby2-router 2&gt;&amp;1 | grep code</pre>}
        {setup && <Input label="Setup code" value={code} onChange={setCode} autoFocus required autoComplete="off" placeholder="XXXX-XXXX-XXXX-XXXX" />}
        <input type="text" name="username" autoComplete="username" value="admin" readOnly hidden />
        <Input label={setup ? 'Choose a password' : 'Password'} type="password" value={password} onChange={setPassword} autoFocus={!setup} required minLength={setup ? 10 : 1}
          autoComplete={setup ? 'new-password' : 'current-password'} hint={setup ? 'At least 10 characters.' : undefined} />
        {setup && <Input label="The same password again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />}
        <Problem>{error}</Problem>
        <Button kind="main" type="submit" busy={busy}>{setup ? 'Set password' : 'Sign in'}</Button>
      </form>
    </main>
  );
}
