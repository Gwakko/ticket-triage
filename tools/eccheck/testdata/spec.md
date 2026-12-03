# fixture catalogue

| ID | Case | Condition | Expected | Test |
|---|---|---|---|---|
| EC-01 | unit only | x | y | T-U |
| EC-02 | integration | x | y | T-I |
| EC-03 | integration and unit | x | y | T-I, T-U |
| EC-04 | api | x | y | T-A |
| EC-05 | flow and unit | x | y | T-F, T-U |
| EC-06 | eval | x | y | T-EV |
| EC-07 | api but only a unit marker | x | y | T-A |
| EC-08 | nothing at all | x | y | T-U |
| EC-09 | tag with extra constraint | x | y | T-I |
| EC-10 | negated tag is not integration | x | y | T-I |
