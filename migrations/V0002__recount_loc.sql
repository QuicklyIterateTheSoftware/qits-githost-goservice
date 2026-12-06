-- qits-3295: the counter now puts Go test files (_test.go, testdata/) in the
-- test column. Drop every stored count so each one is counted again: the
-- list queues every tip it does not find, and a single read counts on a miss.
delete from repository_loc;
