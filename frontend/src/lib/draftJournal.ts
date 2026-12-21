const key = (sessionID: string): string => "yuanjian:pending-draft:" + sessionID;

export const draftJournal = {
  read(sessionID: string): string | null {
    return localStorage.getItem(key(sessionID));
  },
  stage(sessionID: string, text: string): void {
    localStorage.setItem(key(sessionID), text);
  },
  acknowledge(sessionID: string, saved: string): void {
    const entry = key(sessionID);
    if (localStorage.getItem(entry) === saved) localStorage.removeItem(entry);
  },
};
