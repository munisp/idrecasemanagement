-- Document links in letters and e-mails (mail_links.go): a link can be limited to the addresses its message
-- was sent to. Empty / NULL = anyone who confirms their e-mail (as before).
ALTER TABLE public.share_links ADD COLUMN IF NOT EXISTS allowed_emails text[];
