-- Deliberately empty. The up migration cannot be told apart, afterwards, from
-- an administrator saving the same values in the Farm UI, so reverting by value
-- would also undo defaults that were set by hand.
SELECT 1;
