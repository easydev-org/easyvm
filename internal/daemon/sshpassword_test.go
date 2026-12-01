package daemon

// `sshPassword` WAS DELETED WITH THE `.walk` LANGUAGE, and so is its test.
//
// It resolved a walkthrough file's `password:` TEMPLATE VARIABLE (what `{{ password }}` became) so a
// daemon that dialled with an empty password would use the file's own. A file no longer carries a
// password: `ssh` takes the user and the password ON EVERY CALL (`protocol.SSHCredentials`), which
// is the rule that replaced it - a daemon that remembers a password can authenticate a request
// nobody sent.
