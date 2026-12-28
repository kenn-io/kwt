package cmdtest

// DeceptiveName holds characters that Git accepts in a branch name: a C1 control
// that starts a terminal command, and one that reverses the text after it.
const DeceptiveName = "topic\u009b2J\u202egnp"
