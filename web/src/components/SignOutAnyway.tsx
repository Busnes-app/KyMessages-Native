import type { LostAtSignOut } from '../chat/e2ee';
import { ChatDialog } from './chat/ChatModals';

/** Asked when a sign-out would delete unsent messages, or keys that are not in the key backup, may
 * not be, or never go there. `canSend`: this sign-in can still send them. */
export function SignOutAnyway({ lost, canSend, onAnswer }: { lost: LostAtSignOut; canSend: boolean; onAnswer: (anyway: boolean) => void }) {
  const n = lost.unsent.length;
  const one = n === 1;
  const title = !lost.keys && !lost.onlyHere ? (one ? 'A message has not been sent' : 'Some messages have not been sent')
    : n > 0 || lost.unread ? 'Some messages may be lost' : 'Some messages may become unreadable';
  return (
    <ChatDialog title={title} onClose={() => onAnswer(false)}>
      <div className="chat-modal-body">
        {n > 0 && (
          <p>
            {one ? '1 message has not been sent. If you sign out now, it is deleted.' : `${n} messages have not been sent. If you sign out now, they are deleted.`}
            {canSend && (one ? ' To send it, stay signed in, open its conversation and press Retry below the message.' : ' To send them, stay signed in, open their conversations and press Retry below each message.')}
          </p>
        )}
        {lost.unread && <p>Chat could not check this browser for messages that have not been sent. If there are any, signing out deletes them.</p>}
        {lost.keys && (
          <>
            <p>Chat could not make sure that the keys to all your messages are in your key backup. This browser may hold the only copy of some.</p>
            <p>If you sign out now, those keys are deleted, and you may not be able to read the messages again. To keep them, stay signed in, make sure that you are online and that encryption is set up in this browser, and sign out later.</p>
          </>
        )}
        {lost.onlyHere && (
          <p>
            {lost.onlyHere === 'some' ? 'Some messages may only be readable in this browser.' : 'Chat could not check for messages that may only be readable in this browser.'}
            {' If you sign out, you may not be able to read them again. To keep reading them, stay signed in here.'}
          </p>
        )}
      </div>
      <div className="chat-modal-foot">
        <button type="button" className="btn-secondary" onClick={() => onAnswer(true)}>Sign out anyway</button>
        <button type="button" autoFocus onClick={() => onAnswer(false)}>Stay signed in</button>
      </div>
    </ChatDialog>
  );
}
