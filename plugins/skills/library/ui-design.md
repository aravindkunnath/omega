description: Designing or improving a user interface, page, component or mockup.

1. Settle who uses it, the one main action on each screen, and the feeling it should have. Look for existing colors, fonts and components in the project, and reuse them.
2. Choose tokens first: one neutral ramp, one accent, a type scale of 4 or 5 sizes, a 4 or 8 px spacing scale. Write them as CSS variables. Avoid the default look of purple gradients, identical card grids and emoji icons.
3. Build one self-contained file, `design/<name>.html`, with realistic content instead of lorem ipsum.
4. Cover the states: empty, loading, error, long text, hover, keyboard focus.
5. Make it work at 375 px and 1440 px, in light and dark. Body text needs 4.5:1 contrast, touch targets at least 44 px, and real buttons and labels.
6. If a browser is available, take screenshots with run_command to confirm that it renders. Then reread the file as a critic and fix the three weakest things.

Finish with the file path and the main decisions in two or three sentences.
