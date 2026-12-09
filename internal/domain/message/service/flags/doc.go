// Package flags applies flag changes to messages.
//
// Every change allocates its modseq in the same transaction as the write it
// orders, so the modseq commits with the change itself. Readers rely on that:
// modseq order matches commit order, and a change is never observed with a
// modseq that is not yet durable.
package flags
